package dispatcher

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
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

func TestLegacyCertificateQueriesDoNotCoalesceWithBroadcasts(t *testing.T) {
	d := NewOnDemandMessageDispatcher(nil, checkpoint.New(context.Background(), nil, "canary"), "canary").(*messageDispatcher)
	pool := common.InitNodeMessagePool("edge")
	defer pool.ShutDown()
	node := session.NewNodeSession("edge", "project", "cloud", nil, 0, pool, nil)
	kube := fake.NewSimpleClientset()
	secrets := informers.NewSharedInformerFactory(kube, 0).Core().V1().Secrets()
	node.WithLegacyBroadcastJournal(&session.LegacyBroadcastConfig{
		Journal: certsync.NewLegacyBroadcastJournal("journal", "canary", 0, kube, secrets, nil),
	})
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "canary", Name: "media", UID: "secret-uid",
		Labels: map[string]string{"configType": "native", "appName": "miku-agent", "domain": "media.invalid"}}}
	message := func(parent, version, operation string) *beehivemodel.Message {
		return beehivemodel.NewMessage(parent).SetResourceVersion(version).
			BuildRouter("edgecontroller", "resource", "node/edge/canary/secret/media", operation).FillBody(secret)
	}
	first := message("request-a", "1", beehivemodel.ResponseOperation)
	second := message("request-b", "1", beehivemodel.ResponseOperation)
	update := message("", "2", beehivemodel.UpdateOperation)
	d.enqueueDownstreamMessage("edge", pool, first)
	d.enqueueDownstreamMessage("edge", pool, update)
	d.enqueueDownstreamMessage("edge", pool, second)
	if pool.NoAckMessageQueue.Len() != 2 || pool.AckMessageQueue.Len() != 1 {
		t.Fatal("the two query responses and the broadcast must remain independent")
	}
	for _, query := range []*beehivemodel.Message{first, second} {
		if msg, err := pool.GetNoAckMessage(query.GetID()); err != nil || msg != query {
			t.Fatalf("query %s was overwritten: %v", query.GetParentID(), err)
		}
	}
	if msg, err := pool.GetAckMessage(string(secret.UID)); err != nil || msg != update {
		t.Fatalf("broadcast was overwritten by a query: %v", err)
	}
}

func TestAdditionalOnDemandNamespaces(t *testing.T) {
	for _, tc := range []struct {
		namespaces []string
		enabled    bool
	}{
		{[]string{"default"}, false},
		{[]string{"default", "e2e-probe"}, true},
		{nil, false},
	} {
		store := checkpoint.New(context.Background(), nil, tc.namespaces...)
		d := NewOnDemandMessageDispatcher(nil, store, "default").(*messageDispatcher)
		for ns, want := range map[string]bool{"default": true, "e2e-probe": tc.enabled, "other": false, "kube-system": false} {
			if len(tc.namespaces) > 0 && store.Allows(checkpoint.Key{Namespace: ns}) != want {
				t.Errorf("store mismatch for %q in %v", ns, tc.namespaces)
			}
			for _, op := range []string{beehivemodel.InsertOperation, beehivemodel.UpdateOperation, beehivemodel.DeleteOperation, beehivemodel.ResponseOperation} {
				resource, err := messagelayer.BuildResource("edge", ns, "pod", "probe")
				if err != nil {
					t.Fatal(err)
				}
				msg := beehivemodel.NewMessage("").SetResourceVersion("30").BuildRouter("edgecontroller", "resource", resource, op).FillBody(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "probe", UID: "probe-uid"}})
				pool := common.InitNodeMessagePool("edge")
				d.enqueueDownstreamMessage("edge", pool, msg)
				got := pool.AckMessageQueue.Len() == 1
				pool.ShutDown()
				if got != want {
					t.Errorf("%s %s in %v: queued=%v want %v", ns, op, tc.namespaces, got, want)
				}
			}
		}
	}
}

func TestRootCAQueryRepliesStayDistinct(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	store := checkpoint.New(ctx, nil, "default", "e2e-probe")
	d := NewOnDemandMessageDispatcher(nil, store, "default", WithRootCAQueryPriority(true)).(*messageDispatcher)
	pool := common.InitNodeMessagePool("edge")
	defer pool.ShutDown()
	pool.OrderedRootCA = true
	makeMsg := func(parent, ns, name, op string) *beehivemodel.Message {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, UID: "config", ResourceVersion: "3"}}
		return beehivemodel.NewMessage(parent).SetResourceVersion("3").BuildRouter("edgecontroller", "resource", "node/edge/"+ns+"/configmap/"+name, op).FillBody(cm)
	}
	first := makeMsg("a", "default", "kube-root-ca.crt", "response")
	second := makeMsg("b", "default", "kube-root-ca.crt", "response")
	update := makeMsg("", "default", "kube-root-ca.crt", "update")
	for _, m := range []*beehivemodel.Message{first, update, second, makeMsg("q", "elsewhere", "kube-root-ca.crt", "response")} {
		d.enqueueDownstreamMessage("edge", pool, m)
	}
	if pool.AckMessageQueue.Len() != 1 || pool.NoAckMessageQueue.Len() != 2 {
		t.Fatal("lost reply or admitted out-of-scope message")
	}
	for _, m := range []*beehivemodel.Message{first, second} {
		if v, err := pool.GetNoAckMessage(m.GetID()); err != nil || v != m {
			t.Fatal("lost independent response")
		}
	}
	if m, err := pool.GetAckMessage("config"); err != nil || m != update {
		t.Fatal("overwrote reliable update")
	}
	for _, m := range []*beehivemodel.Message{update, makeMsg("", "default", "kube-root-ca.crt", "response"), makeMsg("q", "default", "other", "response")} {
		if d.isRootCAQueryReply("edge", m) {
			t.Fatal("not a CA query")
		}
	}
	if d.isRootCAQueryReply("unrelated", first) {
		t.Fatal("node mismatch")
	}
	// An extra namespace is eligible for reliable workload delivery, but
	// must still use the normal reference-checked path for its ConfigMaps.
	probe := makeMsg("probe", "e2e-probe", "kube-root-ca.crt", "response")
	probe.GetContent().(*corev1.ConfigMap).UID = "probe-config"
	d.enqueueDownstreamMessage("edge", pool, probe)
	if m, err := pool.GetAckMessage("probe-config"); err != nil || m != probe || pool.NoAckMessageQueue.Len() != 2 {
		t.Fatal("extra namespace root CA should stay on the reliable delivery path")
	}
	// Without a single ordered transport, leave the reply on the serial
	// path. A response with no comparable version cannot overtake it either.
	serial := common.InitNodeMessagePool("edge")
	defer serial.ShutDown()
	d.enqueueDownstreamMessage("edge", serial, first)
	if serial.NoAckMessageQueue.Len() != 0 || serial.AckMessageQueue.Len() != 1 {
		t.Fatal("priority bypassed the transport guard")
	}
	for _, rv := range []string{"", "opaque", "0"} {
		msg := makeMsg("query", "default", "kube-root-ca.crt", "response")
		msg.SetResourceVersion(rv)
		msg.Content.(*corev1.ConfigMap).ResourceVersion = rv
		if d.isRootCAQueryReply("edge", msg) {
			t.Errorf("prioritized unorderable version %q", rv)
		}
	}
	d.prioritizeRootCAQueryReplies = false
	if d.isRootCAQueryReply("edge", first) {
		t.Fatal("priority must be opt-in")
	}
}
