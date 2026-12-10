package session

import (
	"context"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	edgeconst "github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func TestLegacyBroadcastNewDomainsAndFirstJoinDoNotTouchObjectSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kube := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(kube, 0)
	journal := certsync.NewLegacyBroadcastJournal("history", "default", kube, factory.Core().V1().Secrets(), nil)
	factory.Start(ctx.Done())
	go journal.Run(ctx)
	secret := func(name, uid string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "default", UID: types.UID(uid), ResourceVersion: "1",
				Labels: map[string]string{edgeconst.ConfigType: edgeconst.Native, edgeconst.AppName: "miku-agent", edgeconst.Domain: name + ".invalid"},
			},
			Data: map[string][]byte{"cert": []byte("synthetic-cert"), "key": []byte("synthetic-key")},
		}
	}
	existing, newDomain := secret("existing", "source-1"), secret("fresh", "source-2")
	for i, obj := range []*corev1.Secret{existing, newDomain} {
		_, err := kube.CoreV1().Secrets("default").Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) {
			return journal.Admit(obj), nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, node := range []string{"edge-existing", "edge-first-join"} {
			ns, conn, checkpoints := newCheckpointSession(t)
			ns.nodeID = node
			ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: journal})
			op := beehivemodel.InsertOperation
			if i == 1 && node == "edge-existing" {
				op = beehivemodel.UpdateOperation // new domain observed by an existing node
			}
			key := "default/secret/" + obj.Name + "/miku-agent/" + obj.Name + ".invalid"
			msg := beehivemodel.NewMessage("").SetResourceVersion("1").
				BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/"+node+"/"+key, op).FillBody(obj)
			enqueueAckMessage(ns.nodeMessagePool, msg)
			conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(wire *beehivemodel.Message) error {
				if wire.GetResource() != key || wire.GetOperation() != op ||
					wire.Content != obj {
					t.Fatal("legacy bookkeeping changed the original wire delivery")
				}
				ns.ReceiveMessageAck(wire.GetID())
				return nil
			}).Times(1)
			consumeOne(t, ns)
			if len(checkpoints.Actions()) != 0 || len(ns.checkpointACKs) != 0 {
				t.Fatal("a journaled certificate wrote or queried a per-node checkpoint")
			}
		}
	}
}

func TestLegacyBroadcastSupersededQueueItemIsDropped(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: "media", Namespace: "default", UID: types.UID("media-uid"), ResourceVersion: "1",
			Labels: map[string]string{edgeconst.ConfigType: edgeconst.Native, edgeconst.AppName: "miku-agent", edgeconst.Domain: "media.invalid"},
		},
		Data: map[string][]byte{"cert": []byte("synthetic-cert"), "key": []byte("synthetic-key")},
	}
	kube := fake.NewSimpleClientset(secret)
	factory := informers.NewSharedInformerFactory(kube, 0)
	j := certsync.NewLegacyBroadcastJournal("history", "default", kube, factory.Core().V1().Secrets(), nil)
	factory.Start(ctx.Done())
	go j.Run(ctx)
	if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) { return j.Admit(secret), nil }); err != nil {
		t.Fatal(err)
	}
	ns, _, checkpoints := newCheckpointSession(t)
	ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: j})
	queued := beehivemodel.NewMessage("").SetResourceVersion("1").
		BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/edge-1/default/secret/media/miku-agent/media.invalid", beehivemodel.UpdateOperation).
		FillBody(secret)
	enqueueAckMessage(ns.nodeMessagePool, queued)

	// Changing to another node generates no replacement for edge-1, so
	// its old queue entry remains current in the dispatcher store.
	directed := secret.DeepCopy()
	directed.ResourceVersion = "2"
	directed.Labels[edgeconst.NodeName] = "another-edge"
	if _, err := kube.CoreV1().Secrets("default").Update(ctx, directed, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) {
		return j.Admission(secret) == certsync.LegacyBroadcastSuperseded, nil
	}); err != nil {
		t.Fatal(err)
	}
	consumeOne(t, ns)
	if _, err := ns.nodeMessagePool.GetAckMessage(string(secret.UID)); err == nil {
		t.Fatal("obsolete broadcast was left in the ACK store")
	}
	if len(checkpoints.Actions()) != 0 {
		t.Fatal("dropping the obsolete broadcast should not persist a checkpoint")
	}
}

func TestLegacyBroadcastRevocationCheckAndWireWriteAreOrdered(t *testing.T) {
	ns, conn, _ := newCheckpointSession(t)
	ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{})
	deletion := beehivemodel.NewMessage("").
		BuildRouter("", "", "default/secret/media/miku-agent/old.invalid", beehivemodel.DeleteOperation)
	update := beehivemodel.NewMessage("").
		BuildRouter("", "", "default/secret/media", beehivemodel.ResponseOperation)

	if ns.legacySecretWriteLock(deletion) != ns.legacySecretWriteLock(update) ||
		ns.legacySecretWriteLock(update) == nil {
		t.Fatal("a normal query response must share ordering with the matching Secret revocation")
	}

	enteredCheck := make(chan struct{})
	releaseDelete := make(chan struct{})
	startedUpdate := make(chan struct{})
	wireOrder := make(chan string, 2)
	deleteDone, updateDone := make(chan error, 1), make(chan error, 1)
	conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(msg *beehivemodel.Message) error {
		wireOrder <- msg.GetOperation()
		ns.ReceiveMessageAck(msg.GetID())
		return nil
	}).Times(2)

	go func() {
		deleteDone <- ns.writeWithAckGuard(deletion, nil, func() error {
			close(enteredCheck)
			<-releaseDelete
			return nil
		}, 1)
	}()
	<-enteredCheck
	go func() {
		updateDone <- ns.writeWithAck(update, func(context.Context) error {
			close(startedUpdate)
			return nil
		}, 1)
	}()
	<-startedUpdate

	select {
	case early := <-wireOrder:
		close(releaseDelete)
		<-deleteDone
		<-updateDone
		t.Fatalf("write %q passed a revocation that was still being validated", early)
	case <-time.After(30 * time.Millisecond):
	}
	close(releaseDelete)
	if err := <-deleteDone; err != nil {
		t.Fatal(err)
	}
	if err := <-updateDone; err != nil {
		t.Fatal(err)
	}
	if first, second := <-wireOrder, <-wireOrder; first != beehivemodel.DeleteOperation || second != beehivemodel.ResponseOperation {
		t.Fatalf("expected delete then response, got %s then %s", first, second)
	}
}
