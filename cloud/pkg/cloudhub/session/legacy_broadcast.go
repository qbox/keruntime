package session

import (
	"context"
	"errors"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	edgeconstants "github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

var errLegacyJournalPending = errors.New("legacy broadcast certificate route not durably admitted")

type LegacyBroadcastConfig struct {
	Journal     *certsync.LegacyBroadcastJournal
	Revocations *rate.Limiter
	Eligible    func(node string) bool
}

func (ns *NodeSession) WithLegacyBroadcastJournal(cfg *LegacyBroadcastConfig) {
	ns.legacyBroadcast = cfg
}

// sendJournaledLegacyBroadcast affects only the checkpoint for an already
// selected legacy message. It does not create another live delivery path.
func (ns *NodeSession) sendJournaledLegacyBroadcast(wire, original *beehivemodel.Message, key string, ref checkpoint.Reference) (bool, error) {
	cfg := ns.legacyBroadcast
	if cfg == nil || ref.Kind != "Secret" || original.GetSource() != modules.EdgeControllerModuleName || original.GetGroup() != edgeconstants.GroupResource {
		return false, nil
	}
	if kind, err := messagelayer.GetResourceType(*original); err != nil || kind != beehivemodel.ResourceTypeSecret {
		return false, nil
	}
	secret, ok := original.GetContent().(*corev1.Secret)
	if !ok || !cfg.Journal.Covers(secret) || secret.Namespace != ref.Namespace || secret.Name != ref.ObjectName {
		return false, nil
	}
	requeue := func() (bool, error) {
		if ns.isCurrentMessage(key, original) {
			monitor.ObjectSyncDeliveryEvents.WithLabelValues("legacy_certificate_journal_wait").Inc()
			// Reconsider without using the normal checkpoint fallback. Creating
			// a checkpoint when the journal is unavailable multiplies writes.
			ns.nodeMessagePool.AckMessageQueue.AddAfter(key, nextCheckpointPrepareWindow()/30)
			return true, errCheckpointRequeued
		}
		return true, nil
	}
	if !ns.isCurrentMessage(key, original) {
		return true, nil
	}
	if !cfg.Journal.Admit(secret) {
		return requeue()
	}
	err := ns.writeWithAck(wire, func(context.Context) error {
		if !ns.isCurrentMessage(key, original) {
			return errCertificateSuperseded
		}
		if !cfg.Journal.Admit(secret) {
			return errLegacyJournalPending
		}
		return nil
	}, 5)
	switch {
	case errors.Is(err, errLegacyJournalPending):
		return requeue()
	case errors.Is(err, errCertificateSuperseded):
		return true, nil
	case err == nil:
		monitor.ObjectSyncDeliveryEvents.WithLabelValues("legacy_certificate_ack_without_checkpoint").Inc()
	}
	return true, err
}

func (ns *NodeSession) syncLegacyBroadcastRevocations() {
	cfg := ns.legacyBroadcast
	var replay certificateReplay
	ticker := time.NewTicker(certificateSyncPollInterval)
	defer ticker.Stop()
	for ns.ctx.Err() == nil {
		if plan := cfg.Journal.Revocations(); plan != nil && cfg.Eligible(ns.nodeID) {
			err := replay.reconcile(ns.ctx, ns.nodeID, plan, time.Now, true, func(id certsync.SourceID, repair bool) error {
				return plan.Visit(ns.nodeID, id, func(r certsync.LegacyBroadcastRevocation) error {
					return r.Message(ns.nodeID, func(msg *beehivemodel.Message) error {
						common.TrimMessage(msg)
						err := ns.writeWithAck(msg, func(ctx context.Context) error {
							if cfg.Revocations != nil {
								if err := cfg.Revocations.Wait(ctx); err != nil {
									return err
								}
							}
							if !cfg.Eligible(ns.nodeID) || !plan.StillRetired(ns.nodeID, r) {
								return errCertificateIneligible
							}
							return nil
						}, 1)
						var writeErr transportWriteError
						if errors.As(err, &writeErr) {
							ns.SetTerminateErr(TransportErr)
							ns.Terminating()
						}
						if err == nil {
							monitor.ObjectSyncDeliveryEvents.WithLabelValues("legacy_certificate_revoked").Inc()
						}
						return err
					})
				})
			}, func() {
				klog.Warningf("legacy certificate revocation repair scheduled for node %s", ns.nodeID)
			})
			if errors.Is(err, errCertificateScanYield) {
				continue
			}
			if err != nil && !errors.Is(err, errCertificateIneligible) {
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
