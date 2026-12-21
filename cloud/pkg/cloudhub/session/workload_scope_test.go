package session

import (
	"errors"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
)

func TestWorkloadReferenceRecheckedAtWrite(t *testing.T) {
	ns, conn, d := newCheckpointSession(t)
	ns.WithCheckpointStore(checkpoint.New(ns.ctx, d, "default", "probe"))
	msg := model.NewMessage("").BuildRouter("edgecontroller", "resource", "probe/secret/key", model.InsertOperation)
	if ns.workloadAllowed(msg) {
		t.Fatal("missing Pod lister allowed delivery")
	}
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	ns.WithWorkloadPods(corelisters.NewPodLister(index))
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "probe"}, Spec: v1.PodSpec{
		NodeName:       "edge-1",
		InitContainers: []v1.Container{{EnvFrom: []v1.EnvFromSource{{SecretRef: &v1.SecretEnvSource{LocalObjectReference: v1.LocalObjectReference{Name: "key"}}}}}},
	}}
	if err := index.Add(pod); err != nil {
		t.Fatal(err)
	}
	// The first attempt reaches the transport but no ACK arrives. Remove the
	// reference before the retry, which must not perform a second write.
	conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(*model.Message) error { return index.Delete(pod) }).Times(1)
	if err := ns.writeWithAckTimeout(msg, nil, nil, 2, time.Millisecond); !errors.Is(err, errWorkloadReferenceGone) {
		t.Fatalf("retry result %v", err)
	}
	if len(ns.checkpointACKs) != 0 {
		t.Fatal("unacknowledged write created a checkpoint")
	}
	msg.SetResourceOperation("default/secret/key", model.InsertOperation)
	if !ns.workloadAllowed(msg) {
		t.Fatal("primary scope changed")
	}
	msg.SetResourceOperation("probe/configmap/key", model.ResponseOperation)
	if ns.workloadAllowed(msg) {
		t.Fatal("unauthorized response allowed")
	}
	msg.FillBody(errors.New("not found"))
	if !ns.workloadAllowed(msg) {
		t.Fatal("error response blocked")
	}
}
