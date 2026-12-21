package session

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

// PendingWithoutStatus excludes ordinary slow starts (image pull, volume
// mount, init containers). These already reached the node.
func PendingWithoutStatus(p *corev1.Pod, now time.Time) bool {
	if p == nil || p.UID == "" || p.Name == "" || p.Spec.NodeName == "" || p.DeletionTimestamp != nil ||
		p.CreationTimestamp.IsZero() || now.Sub(p.CreationTimestamp.Time) < 2*time.Minute ||
		p.Status.Phase != corev1.PodPending || p.Status.StartTime != nil ||
		len(p.Status.ContainerStatuses)+len(p.Status.InitContainerStatuses)+len(p.Status.EphemeralContainerStatuses) != 0 {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status != corev1.ConditionTrue {
			return false
		}
	}
	return true
}

type PendingPodReplay struct {
	Source interface {
		PendingPod(context.Context, string, *common.NodeMessagePool, PendingPodReplay) (*corev1.Pod, error)
	}
	Namespace, Name string
	UID             types.UID
}

func (r PendingPodReplay) Matches(node string, p *corev1.Pod) bool {
	return PendingWithoutStatus(p, time.Now()) && p.Spec.NodeName == node && p.Name == r.Name && p.Namespace == r.Namespace && p.UID == r.UID
}

func (ns *NodeSession) sendPendingPodReplay(r PendingPodReplay) (bool, error) {
	q := ns.nodeMessagePool.AckMessageQueue
	// A failed lookup is not proof of a missing ACK. Defer failures to the
	// next scan, which rechecks the owner and bounds retries across sessions.
	skip := func(reason string) (bool, error) {
		q.Forget(r)
		monitor.ObjectSyncDeliveryEvents.WithLabelValues("pending_pod_" + reason).Inc()
		return false, nil
	}
	if ns.checkpointStore == nil || ns.ctx.Err() != nil || r.UID == "" {
		return skip("skipped")
	}
	key := checkpoint.Key{Namespace: r.Namespace, Name: checkpoint.Name(ns.nodeID, string(r.UID))}
	ctx, cancel := context.WithTimeout(ns.ctx, 2*podReplayLookupTimeout)
	defer cancel()
	rec, err := ns.checkpointStore.Lookup(ctx, key)
	if err != nil {
		return skip("lookup_failed")
	}
	if rec.Confirmed != "" && rec.Confirmed != "0" {
		return skip("confirmed")
	}
	pod, err := r.Source.PendingPod(ctx, ns.nodeID, ns.nodeMessagePool, r)
	if err != nil {
		return skip("lookup_failed")
	}
	if !r.Matches(ns.nodeID, pod) {
		return skip("skipped")
	}
	version, err := checkpoint.ParseVersion(pod.ResourceVersion)
	if err != nil || version == 0 || version < ns.podReplayFloor[string(r.UID)] {
		return skip("skipped")
	}
	if prior, err := ns.nodeMessagePool.GetAckMessage(string(r.UID)); err == nil && prior.GetOperation() == model.DeleteOperation {
		return skip("skipped")
	}
	rec, err = ns.checkpointStore.Prepare(ctx, checkpoint.Reference{Key: key, APIVersion: "v1", Kind: "Pod", ObjectName: r.Name})
	if err != nil || rec.UID == "" {
		return skip("prepare_failed")
	}
	if rec.Confirmed != "" && rec.Confirmed != "0" {
		return skip("confirmed")
	}
	// Preparation can block on the API. A deletion or session handoff during
	// it takes precedence, even if the informer hasn't observed it yet.
	pod, err = r.Source.PendingPod(ctx, ns.nodeID, ns.nodeMessagePool, r)
	if err != nil {
		return skip("lookup_failed")
	}
	if !r.Matches(ns.nodeID, pod) || ctx.Err() != nil {
		return skip("skipped")
	}
	version, err = checkpoint.ParseVersion(pod.ResourceVersion)
	if err != nil || version == 0 || version < ns.podReplayFloor[string(r.UID)] {
		return skip("skipped")
	}
	ack := &onDemandAck{key: key, record: rec, version: pod.ResourceVersion}
	klog.V(2).InfoS("Repairing missing Pending Pod delivery", "node", ns.nodeID, "namespace", r.Namespace, "pod", r.Name, "uid", r.UID, "rv", pod.ResourceVersion)
	return ns.sendPodSnapshot(r, pod, version, "pending_pod_replay", ack)
}
