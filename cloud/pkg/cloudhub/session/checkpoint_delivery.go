package session

import (
	"context"
	"errors"
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	"github.com/kubeedge/kubeedge/cloud/pkg/synccontroller"
	v2 "github.com/kubeedge/kubeedge/edge/pkg/metamanager/dao/v2"
	"github.com/kubeedge/kubeedge/pkg/metaserver/util"
)

const (
	checkpointPrepareBudget  = 8 * time.Second
	checkpointPrepareRetries = 2
	checkpointACKBudget      = 10 * time.Second
	checkpointACKAttempts    = 3
)

var errCheckpointRequeued = errors.New("checkpoint preparation requeued")

type onDemandAck struct {
	key      checkpoint.Key
	record   checkpoint.Record
	version  string
	deleted  bool
	expires  time.Time
	attempts int
}

// WithCheckpointStore is called before the session is started.
func (ns *NodeSession) WithCheckpointStore(store *checkpoint.Store) {
	ns.checkpointStore = store
}

func (ns *NodeSession) checkpointReference(msg *beehivemodel.Message) (checkpoint.Reference, error) {
	nsName, err := messagelayer.GetNamespace(*msg)
	if err != nil {
		return checkpoint.Reference{}, err
	}
	uid, err := common.GetMessageUID(*msg)
	if err != nil || uid == "" {
		return checkpoint.Reference{}, fmt.Errorf("reliable message lacks a source UID")
	}
	var ref checkpoint.Reference
	if nsName != v2.NullNamespace {
		ref.Namespace = nsName
	}
	ref.Name = synccontroller.BuildObjectSyncName(ns.nodeID, uid)
	if len(validation.IsDNS1123Subdomain(ref.Name)) != 0 {
		return checkpoint.Reference{}, fmt.Errorf("invalid checkpoint name")
	}
	if msg.GetOperation() == beehivemodel.DeleteOperation {
		return ref, nil
	}
	ref.ObjectName, err = messagelayer.GetResourceName(*msg)
	if err != nil {
		return checkpoint.Reference{}, err
	}
	ref.Kind = util.GetMessageResourceType(msg)
	ref.APIVersion = util.GetMessageAPIVersion(msg)
	// Some legacy responses carry typed built-in objects without TypeMeta.
	if ref.Kind == "" || ref.APIVersion == "" {
		if obj, ok := msg.Content.(runtime.Object); ok {
			gvks, _, _ := scheme.Scheme.ObjectKinds(obj)
			if len(gvks) == 1 && gvks[0].Version != runtime.APIVersionInternal {
				ref.Kind = gvks[0].Kind
				ref.APIVersion = gvks[0].GroupVersion().String()
			}
		}
	}
	if ref.Kind == "" || ref.APIVersion == "" {
		return checkpoint.Reference{}, fmt.Errorf("reliable message lacks a checkpoint kind or API version")
	}
	return ref, nil
}

func (ns *NodeSession) sendOnDemandAckMessage(copyMsg, msg *beehivemodel.Message, key string) error {
	deleted := msg.GetOperation() == beehivemodel.DeleteOperation
	ref, err := ns.checkpointReference(msg)
	if err != nil {
		// Never turn a delete without a source UID into a name-only operation.
		// In particular the orphan-Pod producer must report the old Pod's UID.
		if uid, _ := common.GetMessageUID(*msg); deleted && uid == "" {
			monitor.ObjectSyncDeliveryEvents.WithLabelValues("unsafe_delete_rejected").Inc()
			klog.Warningf("rejecting delete without UID for node %s, message %s", ns.nodeID, msg.GetID())
			return nil
		}
		return ns.sendUntracked(copyMsg, msg, key, "untracked_metadata", err)
	}
	var version uint64
	if !deleted {
		version, err = checkpoint.ParseVersion(msg.GetResourceVersion())
		if err != nil {
			return ns.sendUntracked(copyMsg, msg, key, "untracked_metadata", fmt.Errorf("non-numeric source version"))
		}
	}

	ctx, cancel := context.WithTimeout(ns.ctx, checkpointPrepareBudget)
	var record checkpoint.Record
	if deleted {
		record, err = ns.checkpointStore.Lookup(ctx, ref.Key)
	} else {
		record, err = ns.checkpointStore.Prepare(ctx, ref)
	}
	cancel()
	if err != nil {
		if ns.ctx.Err() != nil {
			return ns.ctx.Err()
		}
		if checkpoint.Permanent(err) {
			return ns.sendUntracked(copyMsg, msg, key, "untracked_prepare_permanent", err)
		}
		if ns.nodeMessagePool.AckMessageQueue.NumRequeues(key) >= checkpointPrepareRetries {
			return ns.sendUntracked(copyMsg, msg, key, "untracked_prepare_exhausted", err)
		}
		if ns.isCurrentMessage(key, msg) {
			ns.nodeMessagePool.AckMessageQueue.AddRateLimited(key)
			klog.V(4).Infof("retrying checkpoint preparation for node %s: %v", ns.nodeID, err)
			return errCheckpointRequeued
		}
		return nil
	}
	stamp, _ := common.GetMessageDeletionTimestamp(msg)
	if !deleted && stamp == nil && msg.GetOperation() != beehivemodel.InsertOperation &&
		msg.GetOperation() != beehivemodel.ResponseOperation {
		if confirmed, err := checkpoint.ParseVersion(record.Confirmed); err == nil && confirmed != 0 && version <= confirmed {
			return nil
		}
	}
	if !ns.isCurrentMessage(key, msg) {
		return nil
	}
	if err = ns.writeWithAck(copyMsg, nil, 5); err != nil {
		return err
	}
	// A delete without a checkpoint only needs confirmation from the edge.
	if record.UID != "" {
		ns.pendingCheckpoint = &onDemandAck{
			key: ref.Key, record: record, version: msg.GetResourceVersion(), deleted: deleted,
			expires: time.Now().Add(checkpointACKBudget),
		}
	}
	return nil
}

func (ns *NodeSession) isCurrentMessage(key string, msg *beehivemodel.Message) bool {
	// The dispatcher can coalesce a newer message during an API request.
	// Workqueue.Done will make its key available again.
	current, err := ns.nodeMessagePool.GetAckMessage(key)
	return err == nil && current.GetID() == msg.GetID()
}

func (ns *NodeSession) sendUntracked(copyMsg, msg *beehivemodel.Message, key, reason string, err error) error {
	if !ns.isCurrentMessage(key, msg) {
		return nil
	}
	monitor.ObjectSyncDeliveryEvents.WithLabelValues(reason).Inc()
	klog.Warningf("sending reliable message %s to node %s without checkpoint (%s): %v", msg.GetID(), ns.nodeID, reason, err)
	return ns.writeWithAck(copyMsg, nil, 5)
}

func (ns *NodeSession) stopCheckpointRetry(p *onDemandAck, reason string, err error) {
	ns.pendingCheckpoint = nil
	monitor.ObjectSyncDeliveryEvents.WithLabelValues(reason).Inc()
	klog.Warningf("could not persist edge ACK for node %s, checkpoint %s/%s after %d attempts (%s): %v",
		ns.nodeID, p.key.Namespace, p.key.Name, p.attempts, reason, err)
}

func (ns *NodeSession) commitPendingCheckpoint() (bool, error) {
	p := ns.pendingCheckpoint
	ctx, cancel := context.WithDeadline(ns.ctx, p.expires)
	defer cancel()
	if ns.ctx.Err() != nil {
		return true, nil
	}
	if ctx.Err() != nil {
		ns.stopCheckpointRetry(p, "ack_persist_exhausted", ctx.Err())
		return false, nil
	}

	p.attempts++
	var err error
	if p.deleted {
		err = ns.checkpointStore.Remove(ctx, p.key, p.record)
	} else {
		err = ns.checkpointStore.Acknowledge(ctx, p.key, p.record.UID, p.version)
	}
	if err == nil {
		ns.pendingCheckpoint = nil
		return false, nil
	}
	if ns.ctx.Err() != nil {
		return true, nil
	}
	if checkpoint.Permanent(err) {
		ns.stopCheckpointRetry(p, "ack_persist_permanent", err)
		return false, nil
	}
	if p.attempts >= checkpointACKAttempts || ctx.Err() != nil {
		ns.stopCheckpointRetry(p, "ack_persist_exhausted", err)
		return false, nil
	}

	// Only delay this node's ACK worker, and only while the budget remains.
	timer := time.NewTimer((250 * time.Millisecond) << (p.attempts - 1))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		if ns.ctx.Err() != nil {
			return true, nil
		}
		ns.stopCheckpointRetry(p, "ack_persist_exhausted", err)
	case <-timer.C:
		// Retry persistence, not the already acknowledged edge send.
	}
	return false, nil
}
