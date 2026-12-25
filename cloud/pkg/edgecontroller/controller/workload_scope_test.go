package controller

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/core/model"
	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/workloadref"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/manager"
)

func TestAdditionalWorkloadScope(t *testing.T) {
	old := hubconfig.Config
	defer func() { hubconfig.Config = old }()
	const ns = "e2e-probe"
	hubconfig.Config.AdditionalObjectSyncNamespaces = []string{ns}
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, workloadref.Indexers([]string{ns}))
	p := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "probe"}, Spec: v1.PodSpec{
		NodeName: "edge", Volumes: []v1.Volume{{VolumeSource: v1.VolumeSource{Projected: &v1.ProjectedVolumeSource{Sources: []v1.VolumeProjection{
			{Secret: &v1.SecretProjection{LocalObjectReference: v1.LocalObjectReference{Name: "needed"}}},
			{ConfigMap: &v1.ConfigMapProjection{LocalObjectReference: v1.LocalObjectReference{Name: "settings"}}},
		}}}}},
	}}
	add := func(p *v1.Pod) {
		t.Helper()
		if err := index.Add(p); err != nil {
			t.Fatal(err)
		}
	}
	add(p)
	for _, state := range []string{"unscheduled", "other-node", "other-namespace", "terminating", "succeeded", "failed"} {
		q := p.DeepCopy()
		q.Name = state
		q.Spec.Volumes[0].Projected.Sources[0].Secret.Name = "unrelated"
		switch state {
		case "unscheduled":
			q.Spec.NodeName = ""
		case "other-node":
			q.Spec.NodeName = "other"
		case "other-namespace":
			q.Namespace = "default"
		case "terminating":
			now := metav1.Now()
			q.DeletionTimestamp = &now
		case "succeeded":
			q.Status.Phase = v1.PodSucceeded
		case "failed":
			q.Status.Phase = v1.PodFailed
		}
		add(q)
	}
	layer := &certsyncRecordingLayer{}
	secrets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	uc := &UpstreamController{messageLayer: layer, podIndex: index, secretLister: corelisters.NewSecretLister(secrets)}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: ns, Name: name, UID: "sample", ResourceVersion: "37"}
	}
	needed := &v1.Secret{ObjectMeta: meta("needed"), Data: map[string][]byte{"value": []byte("test")}}
	unrelated := &v1.Secret{ObjectMeta: meta("unrelated"), Type: v1.SecretTypeServiceAccountToken}
	unrelated.Labels = map[string]string{constants.ConfigType: constants.Native}
	for _, s := range []*v1.Secret{needed, unrelated} {
		if err := secrets.Add(s); err != nil {
			t.Fatal(err)
		}
	}
	directed := needed.DeepCopy()
	directed.Labels = map[string]string{constants.ConfigType: constants.Native, constants.NodeName: "other"}
	cm := &v1.ConfigMap{ObjectMeta: meta("settings")}
	uc.dispatchSecretList("edge", []*v1.Secret{unrelated, directed, needed, {ObjectMeta: meta("settings")}})
	uc.dispatchConfigMapList("edge", []*v1.ConfigMap{{ObjectMeta: meta("needed")}, cm})
	if len(layer.sent) != 2 || layer.sent[0].GetContent() != needed || layer.sent[1].GetContent() != cm {
		t.Fatalf("unexpected reconnect snapshot, got %d messages", len(layer.sent))
	}
	checkQuery := func(name string, allow bool) {
		t.Helper()
		r, err := messagelayer.BuildResource("edge", ns, model.ResourceTypeSecret, name)
		if err != nil {
			t.Fatal(err)
		}
		msg := model.NewMessage("").BuildRouter("metaManager", constants.GroupResource, r, model.QueryOperation)
		obj, err := kubeClientGet(uc, ns, name, model.ResourceTypeSecret, *msg)
		if allow && (err != nil || obj == nil) || !allow && (!errors.IsNotFound(err) || obj != nil) {
			t.Fatalf("query %s allow=%t error=%v", name, allow, err)
		}
	}
	checkQuery("needed", true)
	checkQuery("unrelated", false)
	dc := &DownstreamController{podIndex: uc.podIndex, lc: &manager.LocationCache{}}
	dc.lc.UpdateEdgeNode("edge")
	dc.lc.AddOrUpdatePod(*p)
	if nodes, _ := dc.workloadTargets(needed, model.ResourceTypeSecret, model.UpdateOperation); len(nodes) != 1 || nodes[0] != "edge" {
		t.Fatalf("missing live target %v", nodes)
	}
	if err := index.Delete(p); err != nil {
		t.Fatal(err)
	}
	checkQuery("needed", false)
	layer.sent = nil
	uc.dispatchSecretList("edge", []*v1.Secret{needed, unrelated})
	if len(layer.sent) != 0 {
		t.Fatal("old consumer received snapshot")
	}
	if nodes, _ := dc.workloadTargets(needed, model.ResourceTypeSecret, model.UpdateOperation); len(nodes) != 0 {
		t.Fatal("stale location allowed update")
	}
	needed.Annotations = map[string]string{"last-applied": "private"}
	nodes, obj := dc.workloadTargets(needed, model.ResourceTypeSecret, model.DeleteOperation)
	tomb := obj.(*v1.Secret)
	if len(nodes) != 1 || nodes[0] != "edge" || tomb.UID != needed.UID || tomb.ResourceVersion != "37" || tomb.Data != nil || tomb.Annotations != nil || needed.Data == nil {
		t.Fatal("expected identity-only deletion without mutating informer object")
	}
}

func TestAdditionalNativeDeletion(t *testing.T) {
	const ns = "e2e-probe"
	old := hubconfig.Config
	t.Cleanup(func() { hubconfig.Config = old })
	hubconfig.Config.AdditionalObjectSyncNamespaces = []string{ns}
	lc := &manager.LocationCache{}
	// Two former consumers remain after the Pods are gone. Only the
	// directed node should see even the data-free delete.
	for _, node := range []string{"target", "other"} {
		lc.UpdateEdgeNode(node)
		lc.AddOrUpdatePod(v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns}, Spec: v1.PodSpec{
			NodeName: node, Volumes: []v1.Volume{
				{VolumeSource: v1.VolumeSource{Secret: &v1.SecretVolumeSource{SecretName: "obj"}}},
				{VolumeSource: v1.VolumeSource{ConfigMap: &v1.ConfigMapVolumeSource{LocalObjectReference: v1.LocalObjectReference{Name: "obj"}}}},
			},
		}})
	}
	dc := &DownstreamController{lc: lc}
	for _, kind := range []string{model.ResourceTypeSecret, model.ResourceTypeConfigmap} {
		t.Run(kind, func(t *testing.T) {
			m := metav1.ObjectMeta{Namespace: ns, Name: "obj", UID: "uid", ResourceVersion: "71",
				Labels:      map[string]string{constants.ConfigType: constants.Native, constants.AppName: "app", constants.NodeName: "target", "extra": "private"},
				Annotations: map[string]string{"last-applied": "private"}}
			var obj metav1.Object
			if kind == model.ResourceTypeSecret {
				m.Labels[constants.Domain] = "test.invalid"
				obj = &v1.Secret{ObjectMeta: m, Data: map[string][]byte{"private": []byte("value")}}
			} else {
				obj = &v1.ConfigMap{ObjectMeta: m, Data: map[string]string{"private": "value"}}
			}
			want := "obj/app"
			if kind == model.ResourceTypeSecret {
				want += "/test.invalid"
			}
			if id := nativeResourceID(obj); id != want {
				t.Errorf("route %q, want %q", id, want)
			}
			targets, tomb := dc.workloadTargets(obj, kind, model.DeleteOperation)
			if len(targets) != 1 || targets[0] != "target" {
				t.Errorf("delete reached %v, want only target", targets)
			}
			if tomb.GetUID() != m.UID || tomb.GetResourceVersion() != m.ResourceVersion || tomb.GetLabels() != nil || tomb.GetAnnotations() != nil || obj.GetLabels()["extra"] != "private" {
				t.Fatal("delete must carry only identity and must not mutate the original")
			}
			switch v := tomb.(type) {
			case *v1.Secret:
				if v.Data != nil || v.StringData != nil {
					t.Fatal("secret data in tombstone")
				}
			case *v1.ConfigMap:
				if v.Data != nil || v.BinaryData != nil {
					t.Fatal("configmap data in tombstone")
				}
			}
			m.Labels[constants.NodeName] = ""
			if targets, _ := dc.workloadTargets(obj, kind, model.DeleteOperation); len(targets) != 0 {
				t.Fatalf("empty target allowed %v", targets)
			}
		})
	}
}

func TestNativeResourceID(t *testing.T) {
	old := hubconfig.Config
	t.Cleanup(func() { hubconfig.Config = old })
	hubconfig.Config.AdditionalObjectSyncNamespaces = []string{"extra"}
	meta := metav1.ObjectMeta{Name: "item", Namespace: "extra", Labels: map[string]string{
		constants.ConfigType: constants.Native, constants.AppName: "app", constants.Domain: "site.test",
	}}
	primary := meta
	primary.Namespace = "default"
	for _, tc := range []struct {
		obj  metav1.Object
		want string
	}{
		{&v1.ConfigMap{ObjectMeta: meta}, "item/app/site.test"},
		{&v1.Secret{ObjectMeta: meta}, "item/app/site.test"},
		{&v1.ConfigMap{ObjectMeta: primary}, "item/app"},
		{&v1.Secret{ObjectMeta: primary}, "item/app/site.test"},
		{&v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "plain", Labels: map[string]string{constants.AppName: "app"}}}, "plain"},
	} {
		if id := nativeResourceID(tc.obj); id != tc.want {
			t.Errorf("%T in %s: %q, want %q", tc.obj, tc.obj.GetNamespace(), id, tc.want)
		}
	}
}

func TestNativeConfigMapSnapshotTarget(t *testing.T) {
	layer := &certsyncRecordingLayer{}
	uc := &UpstreamController{messageLayer: layer}
	for _, node := range []string{"edge", "other", ""} {
		cm := &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "settings", Labels: map[string]string{
			constants.ConfigType: constants.Native, constants.NodeName: node, constants.AppName: "app", constants.Domain: "site.test",
		}}}
		uc.dispatchConfigMapList("edge", []*v1.ConfigMap{cm})
	}
	if len(layer.sent) != 1 || layer.sent[0].GetContent().(*v1.ConfigMap).Labels[constants.NodeName] != "edge" {
		t.Fatalf("expected only ConfigMap for edge, got %d", len(layer.sent))
	}
}

func TestDomainOnlySecretQueryRoute(t *testing.T) {
	old := hubconfig.Config
	t.Cleanup(func() { hubconfig.Config = old })
	hubconfig.Config.AdditionalObjectSyncNamespaces = []string{"extra"}
	for _, ns := range []string{"default", "extra"} {
		t.Run(ns, func(t *testing.T) {
			pods := cache.NewIndexer(cache.MetaNamespaceKeyFunc, workloadref.Indexers([]string{ns}))
			if err := pods.Add(&v1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "consumer"}, Spec: v1.PodSpec{NodeName: "edge", ImagePullSecrets: []v1.LocalObjectReference{{Name: "item"}}}}); err != nil {
				t.Fatal(err)
			}
			secrets := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			secret := &v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "item", Namespace: ns, ResourceVersion: "22", Labels: map[string]string{
				constants.ConfigType: constants.Native, constants.Domain: "site.test",
			}}}
			if err := secrets.Add(secret); err != nil {
				t.Fatal(err)
			}
			layer := &certsyncRecordingLayer{}
			uc := &UpstreamController{messageLayer: layer, podIndex: pods, secretLister: corelisters.NewSecretLister(secrets)}
			resource, err := messagelayer.BuildResource("edge", ns, model.ResourceTypeSecret, "item")
			if err != nil {
				t.Fatal(err)
			}
			req := model.NewMessage("").BuildRouter("metaManager", constants.GroupResource, resource, model.QueryOperation)
			queryInner(uc, *req, model.ResourceTypeSecret)
			uc.dispatchSecretList("edge", []*v1.Secret{secret})
			if len(layer.responses) != 1 || len(layer.sent) != 1 {
				t.Fatal("missing query response or snapshot")
			}
			got := layer.responses[0]
			if got.GetParentID() != req.GetID() || got.GetContent() != secret || got.GetResource() != layer.sent[0].GetResource() || got.GetResource() != resource+"/site.test" {
				t.Fatalf("response %s, snapshot %s", got.GetResource(), layer.sent[0].GetResource())
			}
		})
	}
}
