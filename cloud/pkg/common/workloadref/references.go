// Package workloadref resolves direct Pod dependencies in additional ObjectSync namespaces.
package workloadref

import (
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	podutil "k8s.io/kubernetes/pkg/api/v1/pod"

	"github.com/kubeedge/beehive/pkg/core/model"
)

const indexName = "cloudhubWorkloadReferences"

// Indexers is installed once on the Pod informer shared by CloudHub and
// EdgeController. Both keys change atomically with the cached Pod. Consumers
// never have to wait for a separate event handler to revoke an old reference.
func Indexers(namespaces []string) cache.Indexers {
	scope := sets.NewString(namespaces...)
	return cache.Indexers{indexName: func(obj interface{}) ([]string, error) {
		p := obj.(*v1.Pod)
		if !scope.Has(p.Namespace) || p.Spec.NodeName == "" || p.DeletionTimestamp != nil ||
			p.Status.Phase == v1.PodFailed || p.Status.Phase == v1.PodSucceeded {
			return nil, nil
		}
		var keys []string
		add := func(kind string) func(string) bool {
			return func(name string) bool {
				key := p.Namespace + "/" + kind + "/" + name
				keys = append(keys, key, key+"/"+p.Spec.NodeName)
				return true
			}
		}
		podutil.VisitPodSecretNames(p, add(model.ResourceTypeSecret))
		podutil.VisitPodConfigmapNames(p, add(model.ResourceTypeConfigmap))
		return keys, nil
	}}
}

func lookup(index cache.Indexer, key string) []interface{} {
	if index == nil {
		return nil
	}
	pods, err := index.ByIndex(indexName, key)
	if err != nil {
		klog.ErrorS(err, "Cannot resolve indexed workload references")
		return nil
	}
	return pods
}

// Allows checks only consumers of this exact object on the receiving node.
func Allows(index cache.Indexer, namespace, node, kind, name string) bool {
	if namespace == "" || node == "" || name == "" {
		return false
	}
	return len(lookup(index, namespace+"/"+kind+"/"+name+"/"+node)) != 0
}

// Nodes returns a private set so tombstone routing can add former consumers.
func Nodes(index cache.Indexer, namespace, kind, name string) sets.String {
	nodes := sets.NewString()
	for _, obj := range lookup(index, namespace+"/"+kind+"/"+name) {
		nodes.Insert(obj.(*v1.Pod).Spec.NodeName)
	}
	return nodes
}
