package session

import (
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	edgeconst "github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/viaduct/pkg/conn"
)

func caMessage(op, rv, parent string) *model.Message {
	cm := &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "kube-root-ca.crt", UID: "media-pod", ResourceVersion: rv}, Data: map[string]string{"ca.crt": "data-" + rv}}
	return model.NewMessage(parent).SetResourceVersion(rv).BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/edge-1/default/configmap/kube-root-ca.crt", op).FillBody(cm)
}

func TestRootCAReplyOvertakesQueuedUpdate(t *testing.T) {
	ns, c, _ := newCheckpointSession(t, trackedDeleteRecord())
	ns.WithRootCAQueryPriority("default")
	if ns.nodeMessagePool.OrderedRootCA || ns.rootCA != nil {
		t.Fatal("no split workers on an unordered transport")
	}
	ns.connection = &conn.WSConnection{}
	ns.WithRootCAQueryPriority("default")
	ns.connection = c
	if !ns.nodeMessagePool.OrderedRootCA {
		t.Fatal("priority disabled for WebSocket")
	}
	old := caMessage(model.UpdateOperation, "71", "")
	newer := caMessage(model.ResponseOperation, "72", "query")
	enqueueAckMessage(ns.nodeMessagePool, old)
	enqueueNoAckMessage(ns.nodeMessagePool, newer)
	var sent []*model.Message
	c.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(msg *model.Message) error {
		sent = append(sent, msg)
		if msg.GetOperation() == model.UpdateOperation {
			ns.ReceiveMessageAck(msg.GetID())
		}
		return nil
	}).Times(2)
	if stop, err := ns.syncNoAckMessage(); stop || err != nil {
		t.Fatal(stop, err)
	}
	consumeOne(t, ns)
	if len(sent) != 2 || sent[0].GetParentID() != "query" || sent[1].GetOperation() != model.UpdateOperation || sent[1].GetID() != old.GetID() {
		t.Fatal("lost RPC or reliable delivery")
	}
	for _, msg := range sent {
		if msg.GetResourceVersion() != "72" || msg.Content.(*v1.ConfigMap).Data["ca.crt"] != "data-72" {
			t.Fatal("CA version regressed")
		}
	}
	if old.GetResourceVersion() != "71" || old.Content.(*v1.ConfigMap).ResourceVersion != "71" {
		t.Fatal("modified queued update")
	}
	if len(ns.checkpointACKs) != 1 || (<-ns.checkpointACKs).version != "71" {
		t.Fatal("query changed reliable checkpoint")
	}
}

func TestRootCAOrderFencesRetriesAndRecreation(t *testing.T) {
	o := &rootCAOrder{resource: "default/configmap/kube-root-ca.crt"}
	send := func(op, rv, uid string, stale bool) *model.Message {
		t.Helper()
		msg := caMessage(op, rv, "caller")
		common.TrimMessage(msg)
		msg.Content.(*v1.ConfigMap).UID = types.UID(uid)
		wire, err := o.prepare(msg)
		if stale && !errors.Is(err, errRootCASuperseded) || !stale && err != nil {
			t.Fatalf("%s rv=%s: %v", op, rv, err)
		}
		return wire
	}
	send(model.InsertOperation, "11", "a", false)
	q := send(model.ResponseOperation, "10", "a", false)
	if q.GetParentID() != "caller" || q.GetResourceVersion() != "11" {
		t.Fatal("older reply regressed the cache")
	}
	send(model.DeleteOperation, "12", "a", false)
	send(model.ResponseOperation, "11", "a", true)
	send(model.InsertOperation, "13", "b", false)
	send(model.DeleteOperation, "12", "a", true)
	send(model.UpdateOperation, "11", "a", true)
	if m := send(model.ResponseOperation, "13", "b", false); m.Content.(*v1.ConfigMap).UID != "b" {
		t.Fatal("reused old CA identity")
	}
}

func TestRootCAConcurrentWrites(t *testing.T) {
	ns, c, _ := newCheckpointSession(t)
	ns.rootCA = &rootCAOrder{resource: "default/configmap/kube-root-ca.crt"}
	versions := make(chan string, 2)
	c.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(msg *model.Message) error {
		versions <- msg.GetContent().(*v1.ConfigMap).ResourceVersion
		return nil
	}).Times(2)

	start := make(chan struct{})
	done := make(chan error, 2)
	for _, m := range []*model.Message{caMessage(model.UpdateOperation, "71", ""), caMessage(model.ResponseOperation, "72", "caller")} {
		common.TrimMessage(m)
		go func(msg *model.Message) {
			<-start
			done <- ns.writeOrderedMessage(msg, nil)
		}(m)
	}
	close(start)
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if len(versions) != 2 {
		t.Fatal("missing write")
	}
	first, last := <-versions, <-versions
	if last != "72" {
		t.Fatalf("root CA regression: %s -> %s", first, last)
	}
}
