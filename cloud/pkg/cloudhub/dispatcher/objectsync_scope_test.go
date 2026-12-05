package dispatcher

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	v2 "github.com/kubeedge/kubeedge/edge/pkg/metamanager/dao/v2"
)

func TestReliableNamespaceScope(t *testing.T) {
	for _, tc := range []struct {
		configured, namespace string
		want                  bool
	}{
		{"", "unrelated", true},
		{"owned", "owned", true},
		{"owned", "unrelated", false},
		{"owned", v2.NullNamespace, true},
	} {
		r, err := messagelayer.BuildResource("node1", tc.namespace, "pod", "example")
		if err != nil {
			t.Fatal(err)
		}
		d := &messageDispatcher{objectSyncNamespace: tc.configured}
		// Force-enqueue operations use the same scope as normal versioned updates.
		for _, op := range []string{beehivemodel.InsertOperation, beehivemodel.UpdateOperation, beehivemodel.ResponseOperation, beehivemodel.DeleteOperation} {
			m := beehivemodel.NewMessage("").BuildRouter("edgecontroller", "resource", r, op)
			if got := d.withinReliableScope(m); got != tc.want {
				t.Fatalf("scope=%q namespace=%q op=%s accepted=%v want %v", tc.configured, tc.namespace, op, got, tc.want)
			}
		}
	}
}

func TestOnDemandDispatcherScopeAndCoalescing(t *testing.T) {
	store := checkpoint.New(context.Background(), nil, "canary")
	d := NewOnDemandMessageDispatcher(nil, store, "canary").(*messageDispatcher)
	pool := common.InitNodeMessagePool("edge")
	defer pool.ShutDown()
	message := func(ns, rv, op string) *beehivemodel.Message {
		resource, err := messagelayer.BuildResource("edge", ns, "pod", "media")
		if err != nil {
			t.Fatal(err)
		}
		return beehivemodel.NewMessage("").SetResourceVersion(rv).
			BuildRouter("edgecontroller", "resource", resource, op).
			FillBody(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod-uid", Namespace: ns, Name: "media"}})
	}
	if d.withinReliableScope(message("other", "20", beehivemodel.UpdateOperation)) {
		t.Fatal("out-of-scope reliable update was accepted")
	}
	first := message("canary", "20", beehivemodel.UpdateOperation)
	d.enqueueAckMessage("edge", pool, first)
	d.enqueueAckMessage("edge", pool, message("canary", "19", beehivemodel.UpdateOperation))
	check := func(want *beehivemodel.Message) {
		t.Helper()
		actual, err := pool.GetAckMessage("pod-uid")
		if err != nil || actual.GetID() != want.GetID() || pool.AckMessageQueue.Len() != 1 {
			t.Fatalf("unexpected coalesced queue contents: %v, %v", actual, err)
		}
	}
	check(first)
	insert := message("canary", "19", beehivemodel.InsertOperation)
	d.enqueueAckMessage("edge", pool, insert)
	check(insert)
	del := message("canary", "", beehivemodel.DeleteOperation)
	d.enqueueAckMessage("edge", pool, del)
	d.enqueueAckMessage("edge", pool, message("canary", "21", beehivemodel.UpdateOperation))
	check(del)
}
