package session

import (
	"errors"
	"strings"

	corelisters "k8s.io/client-go/listers/core/v1"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/workloadref"
)

var errWorkloadReferenceGone = errors.New("node no longer references workload resource")

// WithWorkloadPods supplies the shared informer before the session starts.
func (ns *NodeSession) WithWorkloadPods(pods corelisters.PodLister) { ns.workloadPods = pods }

// Recheck at each wire attempt, including retries and untracked fallbacks.
// The edge controller sends data-free tombstones after the last Pod is gone.
// Error responses must still reach a caller waiting for a query result.
func (ns *NodeSession) workloadAllowed(msg *model.Message) bool {
	if ns.checkpointStore == nil || msg.GetOperation() == model.DeleteOperation {
		return true
	}
	if _, ok := msg.Content.(error); ok && msg.GetOperation() == model.ResponseOperation {
		return true
	}
	parts := strings.SplitN(msg.GetResource(), "/", 4)
	if len(parts) < 2 || !ns.checkpointStore.AllowsAdditionalNamespace(parts[0]) {
		return true
	}
	if parts[1] != model.ResourceTypeSecret && parts[1] != model.ResourceTypeConfigmap {
		return true
	}
	return len(parts) >= 3 && workloadref.Lookup(ns.workloadPods, parts[0], ns.nodeID, parts[1])[parts[2]].Has(ns.nodeID)
}
