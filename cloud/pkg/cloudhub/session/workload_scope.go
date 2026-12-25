package session

import (
	"errors"
	"strings"

	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/workloadref"
)

var errWorkloadReferenceGone = errors.New("node no longer references workload resource")

// WithWorkloadPods supplies the shared informer before the session starts.
func (ns *NodeSession) WithWorkloadPods(pods cache.Indexer) { ns.workloadPods = pods }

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
	return len(parts) >= 3 && workloadref.Allows(ns.workloadPods, parts[0], ns.nodeID, parts[1], parts[2])
}
