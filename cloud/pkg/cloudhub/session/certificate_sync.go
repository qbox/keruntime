package session

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

const certificateSyncPollInterval = 5 * time.Second

var (
	errCertificateSuperseded = errors.New("certificate delivery superseded by a newer source state")
	errCertificateIneligible = errors.New("connection not eligible for domain certificate sync")
	errCertificateNotReady   = errors.New("connection eligible for domain certificate revocation only")
)

type CertificateAccessStatus string

const (
	CertificateUnauthenticated CertificateAccessStatus = "no_verified_client_certificate"
	CertificateExpired         CertificateAccessStatus = "client_certificate_expired"
	CertificateNodeIneligible  CertificateAccessStatus = "node_ineligible"
	CertificateNodeNotReady    CertificateAccessStatus = "node_not_ready"
	CertificateNodeReady       CertificateAccessStatus = "node_ready"
)

func (s CertificateAccessStatus) canRevoke() bool {
	return s == CertificateNodeReady || s == CertificateNodeNotReady
}

// CertificateAccess is established once from the TLS connection. Check
// revalidates stream eligibility as the connection and Node state change.
type CertificateAccess struct {
	Check            func() CertificateAccessStatus
	NodeBound        bool
	RejectConnection bool
}

type certificateStream struct {
	catalog     *certsync.Controller
	limit       *rate.Limiter
	repairLimit *rate.Limiter
	revokeLimit *rate.Limiter
	access      CertificateAccess
}

// WithCertificateSync must be called before publishing or starting the session.
func (ns *NodeSession) WithCertificateSync(catalog *certsync.Controller, limit, repairLimit *rate.Limiter, revokeLimit ...*rate.Limiter) {
	ns.certificateSync = &certificateStream{catalog: catalog, limit: limit, repairLimit: repairLimit}
	if len(revokeLimit) != 0 {
		ns.certificateSync.revokeLimit = revokeLimit[0]
	}
}

// SetCertificateAccess installs the session's authorization check before it starts.
func (ns *NodeSession) SetCertificateAccess(access CertificateAccess) {
	ns.certificateSync.access = access
}

func (s *certificateStream) status() CertificateAccessStatus {
	if s.access.Check == nil {
		return CertificateUnauthenticated
	}
	return s.access.Check()
}

// A new connection starts at zero: neither reconnecting nor reusing a node
// name proves that its edge database was wiped. Within a connection, NotReady
// pauses private-key delivery only, and authorization changes never reset progress.
func (ns *NodeSession) syncCertificates() {
	stream := ns.certificateSync
	var reported CertificateAccessStatus
	setStatus := func(status CertificateAccessStatus) {
		if status == reported {
			return
		}
		if reported != "" && reported != CertificateNodeReady {
			monitor.DomainCertificateBlockedSessions.WithLabelValues(string(reported)).Dec()
		}
		reported = status
		if reported != "" && reported != CertificateNodeReady {
			monitor.DomainCertificateBlockedSessions.WithLabelValues(string(reported)).Inc()
		}
	}
	defer setStatus("")
	if stream.access.Check == nil {
		setStatus(CertificateUnauthenticated)
		klog.Warningf("domain certificate sync disabled for node %s on this connection: no verified client certificate", ns.nodeID)
		<-ns.ctx.Done()
		return
	}
	var replay certificateReplay
	ticker := time.NewTicker(certificateSyncPollInterval)
	defer ticker.Stop()
	for ns.ctx.Err() == nil {
		status := stream.status()
		setStatus(status)
		if status == CertificateExpired {
			// An established connection cannot present a replacement certificate.
			// Reconnect so a renewed client certificate can be presented.
			ns.SetTerminateErr(CertificateExpiredErr)
			ns.Terminating()
			return
		}
		if status.canRevoke() {
			if plan := stream.catalog.Snapshot(); plan != nil {
				err := replay.reconcile(ns.ctx, ns.nodeID, plan, time.Now, status == CertificateNodeReady, func(id certsync.SourceID, repair bool) error {
					err := plan.DeliverNodeSource(ns.nodeID, id, stream.access.NodeBound, func(msg *beehivemodel.Message) error {
						err := ns.deliverCertificate(msg, id, plan.Revision(), repair)
						// A large replay can take much longer than a poll. Reflect
						// delivery authorization changes without waiting for it.
						if reported != CertificateNodeReady || errors.Is(err, errCertificateNotReady) || errors.Is(err, errCertificateIneligible) {
							setStatus(stream.status())
						}
						return err
					})
					if errors.Is(err, certsync.ErrDirectedUpdateWithheld) {
						monitor.DomainCertificateNodeBindingRejections.WithLabelValues("directed_update").Inc()
						return nil // A different, node-bound connection gets a fresh replay.
					}
					return err
				}, func() {
					klog.Warningf("domain certificate sync for node %s: retry capacity or attempt budget exceeded; scheduled background repair", ns.nodeID)
				})
				if errors.Is(err, errCertificateScanYield) {
					continue // Recheck access and the catalog, without a five-second pause.
				}
				if err != nil && !errors.Is(err, errCertificateIneligible) {
					return
				}
			}
		}
		select {
		case <-ns.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (ns *NodeSession) deliverCertificate(msg *beehivemodel.Message, source certsync.SourceID, revision uint64, repair bool) error {
	common.TrimMessage(msg)
	stream := ns.certificateSync
	check := func() error {
		if catalog := stream.catalog; catalog != nil {
			// Initial replay may still be in progress when one source changes.
			if current := catalog.Snapshot(); current != nil && current.SourceChangedAfter(source.Namespace, source.Name, revision) {
				return errCertificateSuperseded
			}
		}
		status := stream.status()
		if !status.canRevoke() {
			return errCertificateIneligible
		}
		if msg.GetOperation() != beehivemodel.DeleteOperation &&
			(status != CertificateNodeReady || (stream.catalog != nil && !stream.catalog.CanDeliverLive(source, revision))) {
			return errCertificateNotReady // Defer the live update, not preceding tombstones.
		}
		return nil
	}
	beforeWrite := func(ctx context.Context) error {
		// Discard stale or unauthorized messages before spending rate tokens.
		if err := check(); err != nil {
			return err
		}
		if repair && stream.repairLimit != nil {
			if err := stream.repairLimit.Wait(ctx); err != nil {
				return err
			}
			if err := check(); err != nil {
				return err
			}
		}
		limiter := stream.limit
		if msg.GetOperation() == beehivemodel.DeleteOperation && stream.revokeLimit != nil {
			limiter = stream.revokeLimit
		}
		if limiter != nil {
			if err := limiter.Wait(ctx); err != nil {
				return err
			}
		}
		// State can change while waiting for either limiter.
		if err := check(); err != nil {
			return err
		}
		if stream.catalog != nil && msg.GetOperation() == beehivemodel.DeleteOperation {
			if tombstone, ok := msg.GetContent().(*corev1.Secret); ok && tombstone.Kind == "Secret" &&
				stream.catalog.ProtectUnmanagedReplacement(source) {
				tombstone.TypeMeta = metav1.TypeMeta{}
			}
		}
		return nil
	}
	// An ACK is still required after the edge writes/deletes the Secret.
	err := ns.writeWithAck(msg, beforeWrite, 1)
	if errors.Is(err, errCertificateSuperseded) {
		return nil // The newer plan will deliver this source at its own revision.
	}
	var writeErr transportWriteError
	if errors.As(err, &writeErr) {
		ns.SetTerminateErr(TransportErr)
		ns.Terminating()
	}
	return err
}
