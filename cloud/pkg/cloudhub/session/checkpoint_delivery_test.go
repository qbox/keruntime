package session

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	kt "k8s.io/client-go/testing"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	edgeconst "github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	mockconn "github.com/kubeedge/viaduct/pkg/conn/testing"
)

func newCheckpointSession(t *testing.T, objects ...runtime.Object) (*NodeSession, *mockconn.MockConnection, *fake.FakeDynamicClient) {
	t.Helper()
	c := mockconn.NewMockConnection(gomock.NewController(t))
	ns := NewNodeSession("edge-1", "project", "cloud", c, time.Minute, common.InitNodeMessagePool("edge-1"), nil)
	d := fake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
	root, cancel := context.WithCancel(context.Background())
	ns.WithCheckpointStore(checkpoint.New(root, d))
	t.Cleanup(cancel)
	t.Cleanup(ns.cancelFunc)
	t.Cleanup(ns.nodeMessagePool.ShutDown)
	return ns, c, d
}

func onDemandMessage(op, rv string, content interface{}) *beehivemodel.Message {
	return beehivemodel.NewMessage("").SetResourceVersion(rv).
		BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/edge-1/default/pod/media", op).FillBody(content)
}

func checkpointPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "media", UID: "media-pod"}}
}

func expectEdgeAck(t *testing.T, ns *NodeSession, c *mockconn.MockConnection, want *beehivemodel.Message) {
	t.Helper()
	c.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(sent *beehivemodel.Message) error {
		if sent.GetID() != want.GetID() || sent.GetResource() != "default/pod/media" {
			t.Fatalf("unexpected wire message %s %s", sent.GetID(), sent.GetResource())
		}
		ns.ReceiveMessageAck(sent.GetID())
		return nil
	}).Times(1)
}

func consumeOne(t *testing.T, ns *NodeSession) {
	t.Helper()
	if stop, err := ns.syncAckMessage(); stop || err != nil {
		t.Fatalf("session stopped=%t, err=%v", stop, err)
	}
}

func TestOnDemandMalformedMetadataStillDeliversWireACK(t *testing.T) {
	for _, msg := range []*beehivemodel.Message{
		onDemandMessage(beehivemodel.InsertOperation, "73", &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"namespace": "default", "name": "media", "uid": "media-pod"},
		}}),
		onDemandMessage(beehivemodel.ResponseOperation, "not-numeric", checkpointPod()),
	} {
		ns, c, d := newCheckpointSession(t)
		enqueueAckMessage(ns.nodeMessagePool, msg)
		expectEdgeAck(t, ns, c, msg)
		consumeOne(t, ns)
		if len(ns.checkpointACKs) != 0 || len(d.Actions()) != 0 {
			t.Fatal("untracked delivery must not touch the checkpoint API")
		}
	}
}

func TestOnDemandUIDLessDeleteCannotReplaceUIDFencedDelete(t *testing.T) {
	ns, c, d := newCheckpointSession(t)
	pod := checkpointPod()
	pod.UID = ""
	enqueueAckMessage(ns.nodeMessagePool, onDemandMessage(beehivemodel.DeleteOperation, "", pod))
	consumeOne(t, ns)
	msg := onDemandMessage(beehivemodel.DeleteOperation, "", checkpointPod())
	enqueueAckMessage(ns.nodeMessagePool, msg)
	expectEdgeAck(t, ns, c, msg)
	consumeOne(t, ns)
	a := d.Actions()
	if len(a) != 1 || a[0].(kt.GetAction).GetName() != checkpoint.Name("edge-1", "media-pod") || len(ns.checkpointACKs) != 0 {
		t.Fatalf("UID-fenced delete with no checkpoint should still get wire ACK: %v", a)
	}
}

func TestOnDemandPreflightPermanentDoesNotRetryIndefinitely(t *testing.T) {
	ns, c, d := newCheckpointSession(t)
	d.PrependReactor("get", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "objectsyncs"}, checkpoint.Name("edge-1", "media-pod"), nil)
	})
	msg := onDemandMessage(beehivemodel.InsertOperation, "7", checkpointPod())
	enqueueAckMessage(ns.nodeMessagePool, msg)
	expectEdgeAck(t, ns, c, msg)
	consumeOne(t, ns)
	if len(d.Actions()) != 1 || len(ns.checkpointACKs) != 0 || ns.nodeMessagePool.AckMessageQueue.Len() != 0 {
		t.Fatalf("preflight 403 did not fall back: %v", d.Actions())
	}
}

func TestOnDemandACKPersistenceUnblocksNextMessage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		apiErr   error
		attempts int
	}{
		{"permanent", apierrors.NewForbidden(schema.GroupResource{Resource: "objectsyncs"}, checkpoint.Name("edge-1", "media-pod"), nil), 1},
		{"exhausted", apierrors.NewTooManyRequests("retry", 0), checkpointACKAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": "reliablesyncs.kubeedge.io/v1alpha1", "kind": "ObjectSync",
				"metadata": map[string]interface{}{"namespace": "default", "name": checkpoint.Name("edge-1", "media-pod"), "uid": "cp", "resourceVersion": "1"},
				"status":   map[string]interface{}{"objectResourceVersion": "0"},
			}}
			ns, c, d := newCheckpointSession(t, cp)
			attempts := 0
			d.PrependReactor("update", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
				attempts++
				return true, nil, tc.apiErr
			})
			first := onDemandMessage(beehivemodel.InsertOperation, "7", checkpointPod())
			enqueueAckMessage(ns.nodeMessagePool, first)
			expectEdgeAck(t, ns, c, first)
			consumeOne(t, ns)
			if len(ns.checkpointACKs) != 1 {
				t.Fatal("expected pending ACK")
			}

			nextPod := checkpointPod()
			nextPod.UID = "replacement"
			next := onDemandMessage(beehivemodel.ResponseOperation, "nonnumeric", nextPod)
			enqueueAckMessage(ns.nodeMessagePool, next)
			expectEdgeAck(t, ns, c, next)
			consumeOne(t, ns) // Still delivers with the previous ACK pending.
			ns.persistCheckpoint(<-ns.checkpointACKs)
			if len(ns.checkpointACKs) != 0 || attempts != tc.attempts {
				t.Fatalf("ACK persistence attempts = %d, want %d", attempts, tc.attempts)
			}
		})
	}
}

func TestOnDemandPreflightRetriesThenDeliversWithoutCheckpoint(t *testing.T) {
	ns, c, d := newCheckpointSession(t)
	d.PrependReactor("get", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewTooManyRequests("retry", 0)
	})
	msg := onDemandMessage(beehivemodel.InsertOperation, "7", checkpointPod())
	enqueueAckMessage(ns.nodeMessagePool, msg)
	expectEdgeAck(t, ns, c, msg)
	for i := 0; i <= checkpointPrepareRetries; i++ {
		consumeOne(t, ns)
	}
	if len(d.Actions()) != 1+checkpointPrepareRetries || len(ns.checkpointACKs) != 0 ||
		ns.nodeMessagePool.AckMessageQueue.NumRequeues("media-pod") != 0 {
		t.Fatalf("preflight retry did not end with untracked delivery: %v", d.Actions())
	}
}

func TestOnDemandACKedDeleteReleasesMessageStore(t *testing.T) {
	ns, c, _ := newCheckpointSession(t)
	msg := onDemandMessage(beehivemodel.DeleteOperation, "", checkpointPod())
	enqueueAckMessage(ns.nodeMessagePool, msg)
	expectEdgeAck(t, ns, c, msg)
	consumeOne(t, ns)
	key, _ := common.AckMessageKeyFunc(msg)
	if _, err := ns.nodeMessagePool.GetAckMessage(key); err == nil {
		t.Fatal("delete ACK retained its full message")
	}
}

func trackedDeleteRecord() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "reliablesyncs.kubeedge.io/v1alpha1", "kind": "ObjectSync",
		"metadata": map[string]interface{}{"namespace": "default", "name": checkpoint.Name("edge-1", "media-pod"), "uid": "cp", "resourceVersion": "1"},
		"status":   map[string]interface{}{"objectResourceVersion": "1"},
	}}
}

func TestTrackedDeleteDefersYoungDeleteWhenCleanupQueueIsFull(t *testing.T) {
	ns, c, d := newCheckpointSession(t, trackedDeleteRecord())
	for i := 0; i < checkpointDeleteCapacity; i++ {
		ns.checkpointDeletes <- onDemandAck{}
	}
	msg := onDemandMessage(beehivemodel.DeleteOperation, "", checkpointPod())
	enqueueAckMessage(ns.nodeMessagePool, msg)
	consumeOne(t, ns) // A full cleanup queue must not send the delete at all.
	key, _ := common.AckMessageKeyFunc(msg)
	if _, err := ns.nodeMessagePool.GetAckMessage(key); err != nil {
		t.Fatal("deferred deletion was lost")
	}
	<-ns.checkpointDeletes
	expectEdgeAck(t, ns, c, msg)
	ns.nodeMessagePool.AckMessageQueue.Add(key)
	consumeOne(t, ns)
	for len(ns.checkpointDeletes) > 1 {
		<-ns.checkpointDeletes
	}
	ack := <-ns.checkpointDeletes
	if !ack.deleted || ack.record.UID != "cp" {
		t.Fatalf("tracked delete lost its cleanup record: %+v", ack)
	}
	ns.persistCheckpoint(ack)
	actions := d.Actions()
	if actions[len(actions)-1].GetVerb() != "delete" {
		t.Fatalf("tracked delete did not clean its checkpoint: %v", actions)
	}
}

func TestTrackedDeleteWithFullCleanupQueueSendsOnceBudgetExpires(t *testing.T) {
	ns, c, d := newCheckpointSession(t, trackedDeleteRecord())
	cleanup := make(chan struct{}, 1)
	gets := 0
	d.PrependReactor("get", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		gets++
		if gets == 1 {
			return false, nil, nil
		}
		record := trackedDeleteRecord()
		record.SetResourceVersion("2")
		if err := unstructured.SetNestedField(record.Object, "2", "status", "objectResourceVersion"); err != nil {
			return true, nil, err
		}
		return true, record, nil
	})
	deletes := 0
	d.PrependReactor("delete", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		deletes++
		if deletes == 1 {
			return true, nil, apierrors.NewConflict(schema.GroupResource{Resource: "objectsyncs"}, trackedDeleteRecord().GetName(), context.Canceled)
		}
		cleanup <- struct{}{}
		return true, nil, nil
	})
	for i := 0; i < checkpointDeleteCapacity; i++ {
		ns.checkpointDeletes <- onDemandAck{}
	}
	msg := onDemandMessage(beehivemodel.DeleteOperation, "3", checkpointPod())
	msg.Header.Timestamp = time.Now().Add(-checkpointDeleteWait - time.Second).UnixMilli()
	enqueueAckMessage(ns.nodeMessagePool, msg)
	expectEdgeAck(t, ns, c, msg)
	consumeOne(t, ns)

	key, _ := common.AckMessageKeyFunc(msg)
	if _, err := ns.nodeMessagePool.GetAckMessage(key); err == nil {
		t.Fatal("sent deletion was left in the wire queue")
	}
	if len(ns.checkpointDeletes) != checkpointDeleteCapacity {
		t.Fatal("saturated cleanup queue unexpectedly changed")
	}
	ns.cancelFunc()
	select {
	case <-cleanup:
	case <-time.After(2 * time.Second):
		t.Fatal("replica did not attempt deferred checkpoint cleanup")
	}
	actions := d.Actions()
	if len(actions) != 4 || actions[0].GetVerb() != "get" || actions[1].GetVerb() != "delete" ||
		actions[2].GetVerb() != "get" || actions[3].GetVerb() != "delete" {
		t.Fatalf("expected prepare lookup and one conflict retry on the deferred delete, got %v", actions)
	}
}

func TestExhaustedDeletePersistenceFallsBackToReplica(t *testing.T) {
	ns, c, d := newCheckpointSession(t, trackedDeleteRecord())
	msg := onDemandMessage(beehivemodel.DeleteOperation, "", checkpointPod())
	enqueueAckMessage(ns.nodeMessagePool, msg)
	expectEdgeAck(t, ns, c, msg)
	consumeOne(t, ns)

	recovered := make(chan struct{}, 1)
	attempts := 0
	d.PrependReactor("delete", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		attempts++
		if attempts <= checkpointACKAttempts {
			return true, nil, apierrors.NewTooManyRequests("retry", 0)
		}
		recovered <- struct{}{}
		return true, nil, nil
	})
	ns.persistCheckpoint(<-ns.checkpointDeletes)
	select {
	case <-recovered:
	case <-time.After(2 * time.Second):
		t.Fatal("delete cleanup did not recover after the session's retry budget")
	}
}

func TestExpiredCheckpointRetriesReleaseCapacity(t *testing.T) {
	ns, _, _ := newCheckpointSession(t)
	now := time.Now()
	for i := 0; i < checkpointPrepareCapacity; i++ {
		ns.checkpointRetries[fmt.Sprint(i)] = preparationRetry{expires: now}
	}
	ns.checkpointRetries["active"] = preparationRetry{expires: now.Add(time.Second)}
	ns.clearExpiredCheckpointRetries(now)
	if len(ns.checkpointRetries) != 1 || ns.checkpointRetries["active"].expires.IsZero() {
		t.Fatalf("expected only nonexpired retry, got %v", ns.checkpointRetries)
	}
}
