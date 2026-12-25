package workloadref

import (
	"fmt"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/core/model"
)

func TestSharedReferences(t *testing.T) {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, Indexers([]string{"probe"}))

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
			refs := Nodes(idx, "probe", kind, name)
			if !refs.Equal(want) {
				t.Fatalf("after removing %s: %s consumers %v, want %v", p.Name, name, refs, want)
			}
		}
	}
}

func TestIndexedReferenceChanges(t *testing.T) {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, Indexers([]string{"probe"}))
	p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "probe", Name: "consumer"}, Spec: v1.PodSpec{
		NodeName: "first", ImagePullSecrets: []v1.LocalObjectReference{{Name: "shared"}},
	}}
	update := func(pod *v1.Pod) {
		t.Helper()
		if err := idx.Update(pod.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	check := func(node string, want bool) {
		t.Helper()
		if Allows(idx, "probe", node, model.ResourceTypeSecret, "shared") != want || Nodes(idx, "probe", model.ResourceTypeSecret, "shared").Has(node) != want {
			t.Fatalf("inconsistent consumer %s, want %v", node, want)
		}
	}
	update(p)
	check("first", true)
	if Allows(idx, "probe", "first", model.ResourceTypeConfigmap, "shared") {
		t.Fatal("cross-kind match")
	}
	other := p.DeepCopy()
	other.Namespace = "default"
	update(other)
	if Allows(idx, "default", "first", model.ResourceTypeSecret, "shared") {
		t.Fatal("indexed primary namespace")
	}
	p.Spec.NodeName = "second"
	update(p)
	check("first", false)
	check("second", true)
	p.Spec.ImagePullSecrets[0].Name = "replacement"
	update(p)
	check("second", false)
	p.Spec.ImagePullSecrets[0].Name = "shared"
	update(p)
	check("second", true)
	now := metav1.Now()
	p.DeletionTimestamp = &now
	update(p)
	check("second", false)
}

func BenchmarkWorkloadAllowed(b *testing.B) {
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, Indexers([]string{"probe"}))
	for i := 0; i < 500; i++ {
		n := fmt.Sprintf("edge-%d", i)
		p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: n, Namespace: "probe"}, Spec: v1.PodSpec{NodeName: n, ImagePullSecrets: []v1.LocalObjectReference{{Name: "shared"}}}}
		if err := idx.Add(p); err != nil {
			b.Fatal(err)
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !Allows(idx, "probe", "edge-2", model.ResourceTypeSecret, "shared") {
			b.Fatal("missing")
		}
	}
}
