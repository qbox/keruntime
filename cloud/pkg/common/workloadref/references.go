// Package workloadref resolves direct Pod dependencies in additional ObjectSync namespaces.
package workloadref

import (
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/sets"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"

	"github.com/kubeedge/beehive/pkg/core/model"
)

// References maps object names to the nodes currently using them. Do not
// retain it across events: a Pod may have disappeared or moved in between.
type References map[string]sets.String

// Lookup takes one namespace snapshot, optionally limited to one node.
// Missing Pod information is never a reason to fall back to broadcast.
func Lookup(lister corelisters.PodLister, namespace, node, kind string) References {
	if lister == nil || namespace == "" {
		return nil
	}
	visit := podutil.VisitPodSecretNames
	switch kind {
	case model.ResourceTypeConfigmap:
		visit = podutil.VisitPodConfigmapNames
	case model.ResourceTypeSecret:
	default:
		return nil
	}
	pods, err := lister.Pods(namespace).List(labels.Everything())
	if err != nil {
		klog.ErrorS(err, "Cannot resolve workload references", "namespace", namespace)
		return nil
	}
	refs := References{}
	for _, p := range pods {
		n := p.Spec.NodeName
		if n == "" || (node != "" && node != n) || p.DeletionTimestamp != nil ||
			p.Status.Phase == v1.PodFailed || p.Status.Phase == v1.PodSucceeded {
			continue
		}
		visit(p, func(name string) bool {
			if refs[name] == nil {
				refs[name] = sets.NewString()
			}
			refs[name].Insert(n)
			return true
		})
	}
	return refs
}
