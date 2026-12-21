package workloadref

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/core/model"
)

func TestSharedReferences(t *testing.T) {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	lister := corelisters.NewPodLister(idx)
	ref := v1.LocalObjectReference{Name: "pull"}
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "one"}, Spec: v1.PodSpec{
		NodeName: "edge-1", ImagePullSecrets: []v1.LocalObjectReference{ref},
		Containers: []v1.Container{{Env: []v1.EnvVar{{ValueFrom: &v1.EnvVarSource{
			ConfigMapKeyRef: &v1.ConfigMapKeySelector{LocalObjectReference: v1.LocalObjectReference{Name: "config"}},
		}}}}},
	}}
	second := pod.DeepCopy()
	second.Name = "two"
	other := pod.DeepCopy()
	other.Name = "three"
	other.Spec.NodeName = "edge-2"
	for _, p := range []*v1.Pod{pod, second, other} {
		if err := idx.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []*v1.Pod{pod, second} {
		if err := idx.Delete(p); err != nil {
			t.Fatal(err)
		}
		want := sets.NewString("edge-2")
		if p == pod {
			want.Insert("edge-1")
		}
		for kind, name := range map[string]string{model.ResourceTypeSecret: "pull", model.ResourceTypeConfigmap: "config"} {
			refs := Lookup(lister, "probe", "", kind)
			if len(refs) != 1 || !refs[name].Equal(want) {
				t.Fatalf("after removing %s: %s consumers %v, want %v", p.Name, name, refs, want)
			}
		}
	}
}
