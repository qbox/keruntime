package session

import (
	"context"
	"errors"
	"hash/fnv"
	"strings"
	"sync"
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

const legacyJournalQuotaRetry = 15 * time.Second

var (
	errLegacyJournalPending    = errors.New("legacy broadcast certificate route not durably admitted")
	errLegacyJournalQuota      = errors.New("legacy broadcast certificate route quota reached")
	errLegacyRevocationPending = errors.New("legacy broadcast certificate revocation awaiting confirmation")
)

type LegacyBroadcastConfig struct {
	MessagesPerSecond int
	Journal           *certsync.LegacyBroadcastJournal
	Revocations       *rate.Limiter
	Eligible          func(node string) bool
}

type legacySecretWriteOrder [32]sync.Mutex

func (ns *NodeSession) WithLegacyBroadcastJournal(cfg *LegacyBroadcastConfig) {
	ns.legacyBroadcast = cfg
	if cfg != nil {
		ns.legacySecretOrder = &legacySecretWriteOrder{}
		ns.nodeMessagePool.LegacyCertificateQueryReply = ns.isLegacyCertificateQueryReply
	} else {
		ns.nodeMessagePool.LegacyCertificateQueryReply = nil
	}
}

// legacySecretWriteLock uses namespace/name, not the UID or app/domain
// suffix: both legacy queries and a same-name replacement can touch that
// Secret's cached routes. The lock covers check + send, not the wire ACK.
func (ns *NodeSession) legacySecretWriteLock(msg *beehivemodel.Message) *sync.Mutex {
	if ns.legacySecretOrder == nil {
		return nil
	}
	parts := strings.SplitN(msg.GetResource(), "/", 4)
	if len(parts) < 3 || parts[0] == "" || parts[1] != beehivemodel.ResourceTypeSecret || parts[2] == "" {
		return nil
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(parts[0] + "/" + parts[2]))
	return &ns.legacySecretOrder[h.Sum32()%uint32(len(ns.legacySecretOrder))]
}

func (ns *NodeSession) writeOrderedMessage(msg *beehivemodel.Message, atWrite func() error) error {
	lock := ns.legacySecretWriteLock(msg)
	if lock != nil {
		lock.Lock()
		defer lock.Unlock()
	}
	if err := ns.ctx.Err(); err != nil {
		return err
	}
	if atWrite != nil {
		if lock == nil {
			return errors.New("guarded certificate write has no matching ordering scope")
		}
		if err := atWrite(); err != nil {
			return err
		}
	}
	if !ns.workloadAllowed(msg) {
		return errWorkloadReferenceGone
	}
	if o := ns.rootCA; o != nil && msg.GetResource() == o.resource {
		o.Lock()
		defer o.Unlock()
		if err := ns.ctx.Err(); err != nil {
			return err
		}
		var err error
		if msg, err = o.prepare(msg); err != nil {
			return err
		}
	}
	if err := ns.connection.WriteMessageAsync(msg); err != nil {
		return transportWriteError{err}
	}
	return nil
}

func legacyBroadcastAdmissionError(admission certsync.LegacyBroadcastAdmission) error {
	switch admission {
	case certsync.LegacyBroadcastAdmitted:
		return nil
	case certsync.LegacyBroadcastSuperseded:
		return errCertificateSuperseded
	case certsync.LegacyBroadcastQuotaBlocked:
		return errLegacyJournalQuota
	default:
		return errLegacyJournalPending
	}
}

// isLegacyCertificateQueryReply selects only a response the existing
// EdgeController already authorized. It never obtains a different Secret or
// changes the recipients. Validate the scope on the original node-prefixed path.
func (ns *NodeSession) isLegacyCertificateQueryReply(msg *beehivemodel.Message) bool {
	return ns.legacyCertificateQuerySecret(msg) != nil
}

func (ns *NodeSession) legacyCertificateQuerySecret(msg *beehivemodel.Message) *corev1.Secret {
	cfg := ns.legacyBroadcast
	if cfg == nil || cfg.Journal == nil || msg.GetOperation() != beehivemodel.ResponseOperation ||
		msg.GetParentID() == "" || msg.GetSource() != modules.EdgeControllerModuleName || msg.GetGroup() != edgeconstants.GroupResource {
		return nil
	}
	secret, ok := msg.GetContent().(*corev1.Secret)
	if !ok || !cfg.Journal.Covers(secret) {
		return nil
	}
	kind, kindErr := messagelayer.GetResourceType(*msg)
	namespace, namespaceErr := messagelayer.GetNamespace(*msg)
	name, nameErr := messagelayer.GetResourceName(*msg)
	if kindErr != nil || namespaceErr != nil || nameErr != nil ||
		kind != beehivemodel.ResourceTypeSecret || namespace != secret.Namespace || name != secret.Name {
		return nil
	}
	return secret
}

// Queries complete exactly once on this session. Do not coalesce them with
// broadcasts or wait indefinitely for admission. The error uses the original
// query's parent ID and a keyless error operation so MetaManager won't cache it.
func (ns *NodeSession) sendLegacyCertificateQueryReply(wire *beehivemodel.Message, secret *corev1.Secret) error {
	err := ns.writeOrderedMessage(wire, func() error {
		return legacyBroadcastAdmissionError(ns.legacyBroadcast.Journal.Admission(secret))
	})
	if !errors.Is(err, errCertificateSuperseded) && !errors.Is(err, errLegacyJournalQuota) && !errors.Is(err, errLegacyJournalPending) {
		return err
	}
	reply := beehivemodel.NewErrorMessage(wire, "certificate Secret changed or its journal is not ready; retry the query").
		SetRoute(wire.GetSource(), wire.GetGroup()).SetType(wire.GetType())
	if err := ns.writeOrderedMessage(reply, nil); err != nil {
		return err
	}
	monitor.ObjectSyncDeliveryEvents.WithLabelValues("legacy_certificate_query_retry").Inc()
	return nil
}

// sendJournaledLegacyBroadcast affects only the checkpoint for an already
// selected legacy message. It does not create another live delivery path.
func (ns *NodeSession) sendJournaledLegacyBroadcast(wire, original *beehivemodel.Message, key string, ref checkpoint.Reference, fromWorker bool) (bool, error) {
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
	requeue := func(result string, delay time.Duration) (bool, error) {
		if ns.isCurrentMessage(key, original) {
			monitor.ObjectSyncDeliveryEvents.WithLabelValues(result).Inc()
			// Reconsider without using the normal checkpoint fallback. Creating
			// a checkpoint when the journal is unavailable multiplies writes.
			ns.nodeMessagePool.AckMessageQueue.AddAfter(key, delay)
			return true, errCheckpointRequeued
		}
		return true, nil
	}
	if !ns.isCurrentMessage(key, original) {
		return true, nil
	}
	// Defensive handling if a query response was routed to the ACK queue.
	if ns.isLegacyCertificateQueryReply(original) {
		err := ns.sendLegacyCertificateQueryReply(wire, secret)
		ns.nodeMessagePool.DropAckMessageIfCurrent(key, original)
		return true, err
	}
	var before func(context.Context) error
	if sender := ns.broadcasts; sender != nil && (original.GetOperation() == beehivemodel.InsertOperation || original.GetOperation() == beehivemodel.UpdateOperation) {
		if sender.queue != nil && !fromWorker {
			sender.queue.Add(broadcastKey{key, original.GetID()})
			return true, nil
		}
		before = sender.limit.Wait
	}
	check := func() error {
		if !ns.isCurrentMessage(key, original) {
			return errCertificateSuperseded
		}
		return legacyBroadcastAdmissionError(cfg.Journal.Admission(secret))
	}
	err := ns.writeWithAckGuard(wire, before, check, 5)
	switch {
	case errors.Is(err, errLegacyJournalPending):
		return requeue("legacy_certificate_journal_wait", nextCheckpointPrepareWindow()/30)
	case errors.Is(err, errLegacyJournalQuota):
		return requeue("legacy_certificate_journal_quota_blocked", legacyJournalQuotaRetry)
	case errors.Is(err, errCertificateSuperseded):
		ns.nodeMessagePool.DropAckMessageIfCurrent(key, original)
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
				return ns.revokeLegacyBroadcastRoutes(plan, id)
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

func (ns *NodeSession) revokeLegacyBroadcastRoutes(plan *certsync.LegacyBroadcastRevocations, id certsync.SourceID) error {
	cfg := ns.legacyBroadcast
	return plan.Visit(ns.nodeID, id, func(r certsync.LegacyBroadcastRevocation) error {
		return r.Message(ns.nodeID, func(msg *beehivemodel.Message) error {
			common.TrimMessage(msg)
			err := ns.writeWithAckGuard(msg, func(ctx context.Context) error {
				if cfg.Revocations != nil {
					return cfg.Revocations.Wait(ctx)
				}
				return nil
			}, func() error {
				if !cfg.Eligible(ns.nodeID) {
					return errCertificateIneligible
				}
				switch plan.Admission(ns.nodeID, r) {
				case certsync.LegacyBroadcastAdmitted:
					return nil
				case certsync.LegacyBroadcastSuperseded:
					return errCertificateSuperseded
				default:
					return errLegacyRevocationPending
				}
			}, 1)
			if errors.Is(err, errCertificateSuperseded) {
				return nil // The next revision will revisit this source.
			}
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
}
