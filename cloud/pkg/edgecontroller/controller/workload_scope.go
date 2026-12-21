package controller

import (
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/kubeedge/beehive/pkg/core/model"
	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/workloadref"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func additionalWorkload(namespace string) bool {
	for _, ns := range hubconfig.Config.AdditionalObjectSyncNamespaces {
		if namespace == ns {
			return true
		}
	}
	return false
}

// A native target can narrow a workload reference, never replace it.
func matchesTarget(labels map[string]string, node string) bool {
	target, directed := labels[constants.NodeName]
	return labels[constants.ConfigType] != constants.Native || !directed || (target != "" && target == node)
}

// The reconnect snapshot can contain thousands of unrelated objects. Scan
// the Pod informer at most once per additional namespace and resource kind.
func (uc *UpstreamController) snapshotFilter(node, kind string) func(metav1.Object) bool {
	byNamespace := make(map[string]workloadref.References)
	return func(obj metav1.Object) bool {
		ns := obj.GetNamespace()
		if !additionalWorkload(ns) {
			return true
		}
		refs, ok := byNamespace[ns]
		if !ok {
			refs = workloadref.Lookup(uc.podLister, ns, node, kind)
			byNamespace[ns] = refs
		}
		return refs[obj.GetName()].Has(node) && matchesTarget(obj.GetLabels(), node)
	}
}

// LocationCache remembers past consumers. Only use those for data-free
// tombstones, so deletion can still clean up after the last Pod is gone.
func (dc *DownstreamController) workloadTargets(obj metav1.Object, kind, op string) ([]string, metav1.Object) {
	ns, name := obj.GetNamespace(), obj.GetName()
	labels := obj.GetLabels()
	nodes := workloadref.Lookup(dc.podLister, ns, "", kind)[name]
	if op == model.DeleteOperation {
		if nodes == nil {
			nodes = sets.NewString()
		}
		meta := metav1.ObjectMeta{Name: name, Namespace: ns, UID: obj.GetUID(), ResourceVersion: obj.GetResourceVersion()}
		switch v := obj.(type) {
		case *v1.Secret:
			nodes.Insert(dc.lc.SecretNodes(ns, name)...)
			obj = &v1.Secret{TypeMeta: v.TypeMeta, ObjectMeta: meta}
		case *v1.ConfigMap:
			nodes.Insert(dc.lc.ConfigMapNodes(ns, name)...)
			obj = &v1.ConfigMap{TypeMeta: v.TypeMeta, ObjectMeta: meta}
		}
	}
	var targets []string
	for n := range nodes {
		if dc.lc.IsEdgeNode(n) && matchesTarget(labels, n) {
			targets = append(targets, n)
		}
	}
	return targets, obj
}
