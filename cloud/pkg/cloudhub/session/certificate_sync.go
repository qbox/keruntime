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

// syncCertificates uses one in-memory revision per active connection. Revision
// zero always replays the desired state and the exact retired keys. This is
// intentional: neither a new CloudCore session nor a reused node name proves
// that the edge database was preserved or wiped.
func (ns *NodeSession) syncCertificates() {
	var applied uint64
	ticker := time.NewTicker(certificateSyncPollInterval)
	defer ticker.Stop()
	for {
		if ns.ctx.Err() != nil {
			return
		}
		if plan := ns.certificateSync.catalog.Snapshot(); plan != nil && plan.Revision() > applied {
			revision := plan.Revision()
			err := plan.Visit(ns.nodeID, applied, func(msg *beehivemodel.Message) error {
				return ns.deliverCertificate(msg, revision)
			})
			if err == nil {
				applied = revision
			} else if ns.ctx.Err() == nil {
				klog.Warningf("domain certificate sync for node %s did not finish revision %d: %v", ns.nodeID, revision, err)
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
	err := ns.writeWithAck(msg, beforeWrite)
	if err == errCertificateSuperseded {
		return nil // The newer plan will deliver this source at its own revision.
	}
	return err
}
