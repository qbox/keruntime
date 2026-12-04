package session

import (
	"fmt"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/synccontroller"
	v2 "github.com/kubeedge/kubeedge/edge/pkg/metamanager/dao/v2"
	"github.com/kubeedge/kubeedge/pkg/metaserver/util"
)

type checkpointLookupError struct{ error }

type onDemandAck struct {
	key     checkpoint.Key
	record  checkpoint.Record
	version string
	deleted bool
	delay   time.Duration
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
	ref, err := ns.checkpointReference(msg)
	if err != nil {
		klog.Warningf("malformed on-demand reliable message %s for node %s: %v", msg.GetID(), ns.nodeID, err)
		return nil // Malformed input won't become valid by retrying it.
	}
	deleted := msg.GetOperation() == beehivemodel.DeleteOperation
	var record checkpoint.Record
	if deleted {
		record, err = ns.checkpointStore.Lookup(ns.ctx, ref.Key)
	} else {
		record, err = ns.checkpointStore.Prepare(ns.ctx, ref)
	}
	if err != nil {
		if ns.ctx.Err() != nil {
			return ns.ctx.Err()
		}
		return checkpointLookupError{err}
	}
	stamp, _ := common.GetMessageDeletionTimestamp(msg)
	if !deleted && stamp == nil && msg.GetOperation() != beehivemodel.InsertOperation &&
		msg.GetOperation() != beehivemodel.ResponseOperation &&
		record.Confirmed != "" && record.Confirmed != "0" &&
		synccontroller.CompareResourceVersion(msg.GetResourceVersion(), record.Confirmed) <= 0 {
		return nil
	}
	// The dispatcher may have coalesced a newer message while the API request
	// was in flight. Workqueue.Done will make that key available again.
	current, err := ns.nodeMessagePool.GetAckMessage(key)
	if err != nil || current.GetID() != msg.GetID() {
		return nil
	}
	if err = ns.writeWithAck(copyMsg, nil, 5); err != nil {
		return err
	}
	ns.pendingCheckpoint = &onDemandAck{key: ref.Key, record: record, version: msg.GetResourceVersion(), deleted: deleted}
	return nil
}

func (ns *NodeSession) commitPendingCheckpoint() (bool, error) {
	p := ns.pendingCheckpoint
	var err error
	if p.deleted {
		err = ns.checkpointStore.Remove(ns.ctx, p.key, p.record)
	} else {
		err = ns.checkpointStore.Acknowledge(ns.ctx, p.key, p.record.UID, p.version)
	}
	if err == nil {
		ns.pendingCheckpoint = nil
		return false, nil
	}
	if ns.ctx.Err() != nil {
		return true, nil
	}
	p.delay *= 2
	if p.delay == 0 {
		p.delay = 250 * time.Millisecond
	}
	if p.delay > 5*time.Second {
		p.delay = 5 * time.Second
	}
	klog.V(4).Infof("retaining ACK for checkpoint retry on node %s: %v", ns.nodeID, err)
	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-ns.ctx.Done():
		return true, nil
	case <-timer.C:
		// Retry persistence, not the already acknowledged edge send.
		return false, nil
	}
}
