package session

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
)

const certificateSyncPollInterval = 5 * time.Second

var errCertificateSuperseded = errors.New("certificate delivery superseded by a newer source state")

type certificateStream struct {
	catalog *certsync.Controller
	limit   *rate.Limiter
}

// WithCertificateSync must be called before publishing or starting the session.
func (ns *NodeSession) WithCertificateSync(catalog *certsync.Controller, limit *rate.Limiter) {
	ns.certificateSync = &certificateStream{catalog: catalog, limit: limit}
}

// syncCertificates starts each connection from zero: neither a new session nor
// a reused node name proves that the edge database was preserved or wiped.
func (ns *NodeSession) syncCertificates() {
	var replay certificateReplay
	ticker := time.NewTicker(certificateSyncPollInterval)
	defer ticker.Stop()
	for {
		if ns.ctx.Err() != nil {
			return
		}
		if plan := ns.certificateSync.catalog.Snapshot(); plan != nil {
			if err := replay.reconcile(ns.ctx, plan, time.Now, func(id certsync.SourceID) error {
				err := plan.DeliverSource(ns.nodeID, id, func(msg *beehivemodel.Message) error {
					return ns.deliverCertificate(msg, plan.Revision())
				})
				if err != nil && ns.ctx.Err() == nil {
					klog.Warningf("domain certificate sync for node %s will retry source %s/%s: %v", ns.nodeID, id.Namespace, id.Name, err)
				}
				return err
			}); err != nil {
				return
			}
		}
		select {
		case <-ns.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (ns *NodeSession) deliverCertificate(msg *beehivemodel.Message, revision uint64) error {
	common.TrimMessage(msg)
	secret := msg.GetContent().(*corev1.Secret)
	beforeWrite := func(ctx context.Context) error {
		if limit := ns.certificateSync.limit; limit != nil {
			if err := limit.Wait(ctx); err != nil {
				return err
			}
		}
		if catalog := ns.certificateSync.catalog; catalog != nil {
			// A large initial replay may still be in progress when one source
			// changes. Do not send that source's known stale writes or retries.
			if current := catalog.Snapshot(); current != nil && current.SourceChangedAfter(secret.Namespace, secret.Name, revision) {
				return errCertificateSuperseded
			}
		}
		return nil
	}
	// An ACK is still required after the edge writes/deletes the Secret. The
	// shared route catalog, not ObjectSync, is responsible for offline recovery.
	// One wire attempt per replay pass; a missing ACK backs off only this
	// source instead of holding all later sources through five wire timeouts.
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
