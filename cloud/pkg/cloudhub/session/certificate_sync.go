package session

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/klog/v2"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
)

const certificateSyncPollInterval = 5 * time.Second

var (
	errCertificateSuperseded = errors.New("certificate delivery superseded by a newer source state")
	errCertificateIneligible = errors.New("connection not eligible for domain certificate sync")
)

type certificateStream struct {
	catalog  *certsync.Controller
	limit    *rate.Limiter
	eligible func() bool
}

// WithCertificateSync must be called before publishing or starting the session.
func (ns *NodeSession) WithCertificateSync(catalog *certsync.Controller, limit *rate.Limiter) {
	ns.certificateSync = &certificateStream{catalog: catalog, limit: limit}
}

// SetCertificateEligibility supplies the authorization check for this connection.
// A nil check leaves certificate delivery disabled. Set before starting the session.
func (ns *NodeSession) SetCertificateEligibility(eligible func() bool) {
	ns.certificateSync.eligible = eligible
}

// syncCertificates starts each eligible connection from zero: neither a new
// session nor a reused node name proves that the edge database was wiped.
func (ns *NodeSession) syncCertificates() {
	stream := ns.certificateSync
	if stream.eligible == nil {
		klog.Warningf("domain certificate sync disabled for node %s on this connection: no verified client certificate", ns.nodeID)
		return
	}
	var replay certificateReplay
	ticker := time.NewTicker(certificateSyncPollInterval)
	defer ticker.Stop()
	for {
		if ns.ctx.Err() != nil {
			return
		}
		if stream.eligible() {
			if plan := stream.catalog.Snapshot(); plan != nil {
				err := replay.reconcile(ns.ctx, ns.nodeID, plan, time.Now, func(id certsync.SourceID) error {
					return plan.DeliverNodeSource(ns.nodeID, id, func(msg *beehivemodel.Message) error {
						return ns.deliverCertificate(msg, id, plan.Revision())
					})
				}, func() {
					klog.Warningf("domain certificate sync for node %s: retry capacity or attempt budget exceeded; scheduled background repair", ns.nodeID)
				})
				if errors.Is(err, errCertificateIneligible) {
					replay = certificateReplay{} // Resume from current state when eligibility returns.
				} else if err != nil {
					return
				}
			}
		} else {
			replay = certificateReplay{}
		}
		select {
		case <-ns.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (ns *NodeSession) deliverCertificate(msg *beehivemodel.Message, source certsync.SourceID, revision uint64) error {
	common.TrimMessage(msg)
	beforeWrite := func(ctx context.Context) error {
		if limit := ns.certificateSync.limit; limit != nil {
			if err := limit.Wait(ctx); err != nil {
				return err
			}
		}
		if eligible := ns.certificateSync.eligible; eligible == nil || !eligible() {
			return errCertificateIneligible
		}
		if catalog := ns.certificateSync.catalog; catalog != nil {
			// A large initial replay may still be in progress when one source
			// changes. Do not send that source's known stale writes or retries.
			if current := catalog.Snapshot(); current != nil && current.SourceChangedAfter(source.Namespace, source.Name, revision) {
				return errCertificateSuperseded
			}
		}
		return nil
	}
	// An ACK is still required after the edge writes/deletes the Secret. The
	// shared route catalog, not ObjectSync, is responsible for offline recovery.
	err := ns.writeWithAck(msg, beforeWrite, 1)
	if err == errCertificateSuperseded {
		return nil // The newer plan will deliver this source at its own revision.
	}
	var writeErr transportWriteError
	if errors.As(err, &writeErr) {
		ns.SetTerminateErr(TransportErr)
		ns.Terminating()
	}
	return err
}
