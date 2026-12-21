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
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/manager"
)

func TestAdditionalWorkloadScope(t *testing.T) {
	old := hubconfig.Config
	defer func() { hubconfig.Config = old }()
	const ns = "e2e-probe"
	hubconfig.Config.AdditionalObjectSyncNamespaces = []string{ns}
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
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
	uc := &UpstreamController{messageLayer: layer, podLister: corelisters.NewPodLister(index), secretLister: corelisters.NewSecretLister(secrets)}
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
	dc := &DownstreamController{podLister: uc.podLister, lc: &manager.LocationCache{}}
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
