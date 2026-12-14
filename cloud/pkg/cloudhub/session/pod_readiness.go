package session

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

// Bound how long a repair can wait in front of ordinary workload events.
// Each retry re-enters the tail of the same ordered queue.
const (
	podReplayLookupTimeout = 500 * time.Millisecond
	podReplayACKTimeout    = 500 * time.Millisecond
)

// PodReadinessReplay is an in-process ACK queue key. Source is a pointer to
// the owning controller. Work for one UID coalesces within this session.
type PodReadinessReplay struct {
	Source interface {
		ReadinessPod(node string, replay PodReadinessReplay) *corev1.Pod
	}
	Namespace, Name string
	UID             types.UID
}

func (ns *NodeSession) sendPodReadinessReplay(r PodReadinessReplay) (bool, error) {
	q := ns.nodeMessagePool.AckMessageQueue
	retry := func(result string) (bool, error) {
		if ns.ctx.Err() == nil && q.NumRequeues(r) < 2 {
			q.AddRateLimited(r)
		} else {
			q.Forget(r)
			monitor.ObjectSyncDeliveryEvents.WithLabelValues(result).Inc()
		}
		return false, nil
	}
	if ns.checkpointStore == nil || r.Source.ReadinessPod(ns.nodeID, r) == nil {
		q.Forget(r)
		return false, nil
	}
	// A prior ACK for the same version is not evidence that the edge has
	// reconciled its local status. A newer ACK, however, fences stale data.
	key := checkpoint.Key{Namespace: r.Namespace, Name: checkpoint.Name(ns.nodeID, string(r.UID))}
	ctx, cancel := context.WithTimeout(ns.ctx, podReplayLookupTimeout)
	rec, err := ns.checkpointStore.Lookup(ctx, key)
	cancel()
	if err != nil {
		return retry("pod_readiness_replay_checkpoint_unavailable")
	}
	pod := r.Source.ReadinessPod(ns.nodeID, r)
	if pod == nil {
		q.Forget(r)
		return false, nil
	}
	version, err := checkpoint.ParseVersion(pod.ResourceVersion)
	confirmed, parseErr := checkpoint.ParseVersion(rec.Confirmed)
	if err != nil || version == 0 || (rec.Confirmed != "" && parseErr != nil) || version < confirmed || version < ns.podReplayFloor[string(r.UID)] {
		q.Forget(r)
		return false, nil
	}
	// The normal UID slot may already contain a more recent workload or
	// a delete which takes priority over the cached readiness snapshot.
	if pending, err := ns.nodeMessagePool.GetAckMessage(string(r.UID)); err == nil {
		queued, err := checkpoint.ParseVersion(pending.GetResourceVersion())
		if err != nil || queued > version || pending.GetOperation() == model.DeleteOperation {
			q.Forget(r)
			return false, nil
		}
	}
	resource, err := messagelayer.BuildResource(ns.nodeID, r.Namespace, model.ResourceTypePod, r.Name)
	if err != nil {
		q.Forget(r)
		return false, err
	}
	msg := model.NewMessage("").SetResourceVersion(pod.ResourceVersion).
		BuildRouter(modules.EdgeControllerModuleName, constants.GroupResource, resource, model.UpdateOperation).FillBody(pod)
	common.TrimMessage(msg)
	// Requeue separately on timeout so normal workload messages can progress.
	err = ns.writeWithAckTimeout(msg, nil, nil, 1, podReplayACKTimeout)
	// A lost ACK can still mean the edge applied this full Pod. Fence both
	// queued and late ordinary deliveries before the worker takes another key.
	if err == nil || errors.Is(err, ErrWaitTimeout) {
		if ns.podReplayFloor == nil {
			ns.podReplayFloor = make(map[string]uint64)
		}
		ns.podReplayFloor[string(r.UID)] = version
	}
	if errors.Is(err, ErrWaitTimeout) {
		return retry("pod_readiness_replay_ack_timeout")
	}
	q.Forget(r)
	if err != nil {
		if ns.ctx.Err() == nil {
			ns.SetTerminateErr(TransportErr)
		}
		return true, err
	}
	monitor.ObjectSyncDeliveryEvents.WithLabelValues("pod_readiness_replay_ack").Inc()
	return false, nil
}
