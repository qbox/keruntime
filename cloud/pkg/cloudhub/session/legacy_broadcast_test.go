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
	"github.com/kubeedge/viaduct/pkg/conn"
)

func legacyBroadcastSecret(name, uid string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "default", UID: types.UID(uid), ResourceVersion: "1",
			Labels: map[string]string{edgeconst.ConfigType: edgeconst.Native, edgeconst.AppName: "miku-agent", edgeconst.Domain: name + ".invalid"},
		},
		Data: map[string][]byte{"cert": []byte("synthetic-cert"), "key": []byte("synthetic-key")},
	}
}

func TestLegacyBroadcastNewDomainsAndFirstJoinDoNotTouchObjectSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kube := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(kube, 0)
	journal := certsync.NewLegacyBroadcastJournal("history", "default", 0, kube, factory.Core().V1().Secrets(), nil)
	factory.Start(ctx.Done())
	go journal.Run(ctx)
	existing, newDomain := legacyBroadcastSecret("existing", "source-1"), legacyBroadcastSecret("fresh", "source-2")
	for i, obj := range []*corev1.Secret{existing, newDomain} {
		_, err := kube.CoreV1().Secrets("default").Create(ctx, obj, metav1.CreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) {
			return journal.Admission(obj) == certsync.LegacyBroadcastAdmitted, nil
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
	j := certsync.NewLegacyBroadcastJournal("history", "default", 0, kube, factory.Core().V1().Secrets(), nil)
	factory.Start(ctx.Done())
	go j.Run(ctx)
	if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) { return j.Admission(secret) == certsync.LegacyBroadcastAdmitted, nil }); err != nil {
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

func TestLegacyBroadcastReplayContinuesPastSupersededRevocation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, b := legacyBroadcastSecret("a", "uid-a"), legacyBroadcastSecret("b", "uid-b")
	kube := fake.NewSimpleClientset(a, b)
	factory := informers.NewSharedInformerFactory(kube, 0)
	journal := certsync.NewLegacyBroadcastJournal("history", "default", 0, kube, factory.Core().V1().Secrets(), nil)
	factory.Start(ctx.Done())
	go journal.Run(ctx)
	waitForAdmission := func(secret *corev1.Secret) {
		t.Helper()
		if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) {
			return journal.Admission(secret) == certsync.LegacyBroadcastAdmitted, nil
		}); err != nil {
			t.Fatalf("waiting for %s at version %s: %v", secret.Name, secret.ResourceVersion, err)
		}
	}
	rotate := func(secret *corev1.Secret, domain, version string) *corev1.Secret {
		t.Helper()
		next := secret.DeepCopy()
		next.Labels[edgeconst.Domain], next.ResourceVersion = domain, version
		if _, err := kube.CoreV1().Secrets(next.Namespace).Update(ctx, next, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		return next
	}
	waitForAdmission(a)
	waitForAdmission(b)
	nextA, nextB := rotate(a, "new-a.invalid", "2"), rotate(b, "new-b.invalid", "2")
	waitForAdmission(nextA)
	waitForAdmission(nextB)
	plan := journal.Revocations() // Both original routes are retired at this revision.
	waitForAdmission(rotate(nextA, "a.invalid", "3"))

	ns, conn, _ := newCheckpointSession(t)
	eligible := false
	ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: journal, Eligible: func(string) bool { return eligible }})
	var replay certificateReplay
	run := func() error {
		return replay.reconcile(ctx, ns.nodeID, plan, time.Now, true, func(id certsync.SourceID, _ bool) error {
			return ns.revokeLegacyBroadcastRoutes(plan, id)
		}, func() { t.Fatal("unexpected repair") })
	}
	if err := run(); err != errCertificateIneligible {
		t.Fatalf("expected replay to pause while node is ineligible, got %v", err)
	}
	eligible = true
	conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(msg *beehivemodel.Message) error {
		if msg.GetResource() != "default/secret/b/miku-agent/b.invalid" || msg.GetOperation() != beehivemodel.DeleteOperation {
			t.Fatalf("unexpected revocation %s %s", msg.GetOperation(), msg.GetResource())
		}
		ns.ReceiveMessageAck(msg.GetID())
		return nil
	})
	if err := run(); err != nil || replay.scanned != plan.Revision() || len(replay.failed) != 0 {
		t.Fatalf("expected both sources to finish in one pass, scanned=%d retries=%d err=%v", replay.scanned, len(replay.failed), err)
	}
}

func TestLegacyBroadcastQueuedUpsertDeliversAfterJournalExpansion(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// These route names intentionally share bucket 0, which has one slot
	// under a limit of 32. Let the retired route take that slot.
	old := legacyBroadcastSecret("existing", "old-uid")
	next := legacyBroadcastSecret("next-41", "new-uid")
	kube := fake.NewSimpleClientset(old)
	factory := informers.NewSharedInformerFactory(kube, 0)
	secrets := factory.Core().V1().Secrets()
	journal := certsync.NewLegacyBroadcastJournal("history", "default", 32, kube, secrets, nil)
	factory.Start(ctx.Done())
	go journal.Run(ctx)
	expectAdmission := func(j *certsync.LegacyBroadcastJournal, obj *corev1.Secret, want certsync.LegacyBroadcastAdmission, timeout time.Duration) {
		t.Helper()
		if err := wait.PollImmediate(15*time.Millisecond, timeout, func() (bool, error) {
			return j.Admission(obj) == want, nil
		}); err != nil {
			t.Fatalf("expected %s to reach admission %v, got %v: %v", obj.Name, want, j.Admission(obj), err)
		}
	}
	expectAdmission(journal, old, certsync.LegacyBroadcastAdmitted, 7*time.Second)
	if err := kube.CoreV1().Secrets(old.Namespace).Delete(ctx, old.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.CoreV1().Secrets(next.Namespace).Create(ctx, next, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	expectAdmission(journal, next, certsync.LegacyBroadcastQuotaBlocked, 7*time.Second)

	ns, conn, checkpoints := newCheckpointSession(t)
	ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: journal})
	resource := "default/secret/next-41/miku-agent/next-41.invalid"
	queued := beehivemodel.NewMessage("").SetResourceVersion(next.ResourceVersion).
		BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/edge-1/"+resource, beehivemodel.UpdateOperation).
		FillBody(next)
	enqueueAckMessage(ns.nodeMessagePool, queued)
	consumeOne(t, ns) // No wire write is expected while the historical bucket is full.
	if got, err := ns.nodeMessagePool.GetAckMessage(string(next.UID)); err != nil || got.GetID() != queued.GetID() {
		t.Fatalf("the blocked upsert did not stay queued: %v", err)
	}

	// Roll out a replica with the larger limit against the same journal.
	// The original session and its queue stay with the old replica.
	expanded := certsync.NewLegacyBroadcastJournal("history", "default", 64, kube, secrets, nil)
	go expanded.Run(ctx)
	expectAdmission(expanded, next, certsync.LegacyBroadcastAdmitted, 7*time.Second)
	plan := expanded.Revocations()
	retired := 0
	err := plan.Visit("edge-1", certsync.SourceID{Namespace: old.Namespace, Name: old.Name}, func(r certsync.LegacyBroadcastRevocation) error {
		retired++
		if plan.Admission("edge-1", r) != certsync.LegacyBroadcastAdmitted {
			t.Fatal("the retired route was not eligible for deletion after expansion")
		}
		return nil
	})
	if err != nil || retired != 1 {
		t.Fatalf("expansion did not retain the original revocation: count=%d err=%v", retired, err)
	}

	// The old replica sees the durable write on its periodic refresh. The
	// original workqueue retry must send the original upsert, not an enqueue
	// or a replay created by the expanded replica.
	expectAdmission(journal, next, certsync.LegacyBroadcastAdmitted, 20*time.Second)
	if err := wait.PollImmediate(15*time.Millisecond, legacyJournalQuotaRetry+time.Second, func() (bool, error) {
		return ns.nodeMessagePool.AckMessageQueue.Len() != 0, nil
	}); err != nil {
		t.Fatalf("the delayed retry did not reach the queue: %v", err)
	}
	conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(wire *beehivemodel.Message) error {
		if wire.GetID() != queued.GetID() || wire.GetResource() != resource || wire.GetOperation() != beehivemodel.UpdateOperation {
			t.Fatal("journal expansion did not send the original queued message")
		}
		ns.ReceiveMessageAck(wire.GetID())
		return nil
	}).Times(1)
	consumeOne(t, ns)
	if len(checkpoints.Actions()) != 0 || len(ns.checkpointACKs) != 0 {
		t.Fatal("the blocked or recovered upsert touched ObjectSync")
	}
}

func TestLegacyBroadcastPendingRevocationDoesNotSpendRetryBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := legacyBroadcastSecret("cert", "uid")
	kube := fake.NewSimpleClientset(old)
	factory := informers.NewSharedInformerFactory(kube, 0)
	secrets := factory.Core().V1().Secrets()
	journal := certsync.NewLegacyBroadcastJournal("history", "default", 0, kube, secrets, nil)
	factory.Start(ctx.Done())
	go journal.Run(ctx)
	waitForAdmission := func(secret *corev1.Secret) {
		t.Helper()
		if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) {
			return journal.Admission(secret) == certsync.LegacyBroadcastAdmitted, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	waitForAdmission(old)
	current := old.DeepCopy()
	current.ResourceVersion = "2"
	current.Labels[edgeconst.Domain] = "new.invalid"
	if _, err := kube.CoreV1().Secrets(current.Namespace).Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForAdmission(current)
	plan := journal.Revocations()
	// Simulate the cache/plan mismatch at the wire guard. Do not generate
	// another reconciliation so recovery must retry at the same revision.
	store := secrets.Informer().GetStore()
	if err := store.Delete(current); err != nil {
		t.Fatal(err)
	}

	ns, conn, _ := newCheckpointSession(t)
	ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: journal, Eligible: func(string) bool { return true }})
	var replay certificateReplay
	now := time.Now()
	run := func() {
		t.Helper()
		if err := replay.reconcile(ctx, ns.nodeID, plan, func() time.Time { return now }, true, func(id certsync.SourceID, _ bool) error {
			return ns.revokeLegacyBroadcastRoutes(plan, id)
		}, func() { t.Error("a pending journal revocation scheduled repair") }); err != nil {
			t.Fatal(err)
		}
	}
	for attempt := 0; attempt <= maxCertificateAttemptsPerSource+1; attempt++ {
		run()
		if len(replay.failed) != 0 || !replay.repairAt.IsZero() {
			t.Fatal("a pending journal revocation consumed the failed-write budget")
		}
		now = now.Add(certificateRetryMax)
	}
	if err := store.Add(current); err != nil {
		t.Fatal(err)
	}
	conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(msg *beehivemodel.Message) error {
		if msg.GetResource() != "default/secret/cert/miku-agent/cert.invalid" || msg.GetOperation() != beehivemodel.DeleteOperation {
			t.Fatalf("unexpected revocation %s %s", msg.GetOperation(), msg.GetResource())
		}
		ns.ReceiveMessageAck(msg.GetID())
		return nil
	}).Times(1)
	run()
	run() // Acknowledged work must not be replayed again at the same revision.
}

func TestLegacyBroadcastQueryRepliesCompleteWithoutObjectSync(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := legacyBroadcastSecret("media", "media-uid")
	second := first.DeepCopy()
	second.ResourceVersion = "2"
	second.Data["cert"] = []byte("rotated synthetic certificate")
	kube := fake.NewSimpleClientset(first)
	factory := informers.NewSharedInformerFactory(kube, 0)
	secrets := factory.Core().V1().Secrets()
	ready := certsync.NewLegacyBroadcastJournal("history", "default", 0, kube, secrets, nil)
	unready := certsync.NewLegacyBroadcastJournal("unready", "default", 0, kube, secrets, nil)
	factory.Start(ctx.Done())
	go ready.Run(ctx)
	observe := func(s *corev1.Secret, want certsync.LegacyBroadcastAdmission) {
		t.Helper()
		if err := wait.PollImmediate(15*time.Millisecond, 7*time.Second, func() (bool, error) {
			return ready.Admission(s) == want, nil
		}); err != nil {
			t.Fatalf("admission=%v want %v: %v", ready.Admission(s), want, err)
		}
	}
	observe(first, certsync.LegacyBroadcastAdmitted)

	response := func(parent string, s *corev1.Secret) *beehivemodel.Message {
		return beehivemodel.NewMessage(parent).SetResourceVersion(s.ResourceVersion).
			BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource,
				"node/edge-1/default/secret/media", beehivemodel.ResponseOperation).FillBody(s)
	}
	oldReply := response("query-before-rotation", first)
	if _, err := kube.CoreV1().Secrets(first.Namespace).Update(ctx, second, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	observe(second, certsync.LegacyBroadcastAdmitted)

	for _, tc := range []struct {
		name      string
		journal   *certsync.LegacyBroadcastJournal
		reply     *beehivemodel.Message
		wantError bool
	}{
		{"old response after rotation", ready, oldReply, true},
		{"journal not ready", unready, response("query-during-outage", second), true},
		{"retry after recovery", ready, response("query-after-retry", second), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns, conn, checkpoints := newCheckpointSession(t)
			ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: tc.journal})
			if !ns.nodeMessagePool.LegacyCertificateQueryReply(tc.reply) {
				t.Fatal("response was not identified as an active certificate query")
			}
			enqueueNoAckMessage(ns.nodeMessagePool, tc.reply)
			conn.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(wire *beehivemodel.Message) error {
				if wire.GetParentID() != tc.reply.GetParentID() || wire.GetResource() != "default/secret/media" ||
					wire.GetGroup() != edgeconst.GroupResource || wire.GetSource() != modules.EdgeControllerModuleName {
					t.Fatalf("query response lost wire correlation: %s", wire.String())
				}
				if tc.wantError {
					body, ok := wire.GetContent().(string)
					if wire.GetOperation() != beehivemodel.ResponseErrorOperation || !ok ||
						body != "certificate Secret changed or its journal is not ready; retry the query" || wire.GetResourceVersion() != "" {
						t.Fatal("unavailable response did not return a keyless retry error")
					}
				} else if wire.GetOperation() != beehivemodel.ResponseOperation || wire.GetContent() != second {
					t.Fatal("admitted query did not preserve the latest authorized response")
				}
				return nil // Query replies must not block waiting for a wire ACK.
			}).Times(1)
			if stop, err := ns.syncNoAckMessage(); stop || err != nil {
				t.Fatalf("response stopped=%t err=%v", stop, err)
			}
			pool := ns.nodeMessagePool
			if pool.NoAckMessageQueue.Len() != 0 || len(pool.NoAckMessageStore.List()) != 0 ||
				pool.AckMessageQueue.Len() != 0 || len(checkpoints.Actions()) != 0 || len(ns.checkpointACKs) != 0 {
				t.Fatal("completed query was retained, requeued, or touched ObjectSync")
			}
		})
	}
}

func admittedBroadcast(t *testing.T) (*certsync.LegacyBroadcastJournal, *corev1.Secret) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	kube := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(kube, 0)
	journal := certsync.NewLegacyBroadcastJournal("history", "default", 0, kube, factory.Core().V1().Secrets(), nil)
	factory.Start(ctx.Done())
	go journal.Run(ctx)
	secret := legacyBroadcastSecret("domain", "secret-uid")
	if _, err := kube.CoreV1().Secrets("default").Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollImmediate(10*time.Millisecond, 7*time.Second, func() (bool, error) {
		return journal.Admission(secret) == certsync.LegacyBroadcastAdmitted, nil
	}); err != nil {
		t.Fatal(err)
	}
	return journal, secret
}

// A slow background certificate must not consume the workload sender.
func TestPacedCertificateDoesNotBlockPodOrCreateCheckpoint(t *testing.T) {
	journal, secret := admittedBroadcast(t)
	ns, transport, api := newCheckpointSession(t, trackedDeleteRecord())
	ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{Journal: journal, MessagesPerSecond: 20})
	ns.broadcasts = newBroadcastSender(&conn.WSConnection{}, 20)
	defer ns.broadcasts.queue.ShutDown()
	cert := beehivemodel.NewMessage("").SetResourceVersion("1").BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource, "node/edge-1/default/secret/domain/miku-agent/domain.invalid", beehivemodel.InsertOperation).FillBody(secret)
	enqueueAckMessage(ns.nodeMessagePool, cert)
	consumeOne(t, ns)
	if ns.broadcasts.queue.Len() != 1 || len(api.Actions()) != 0 {
		t.Fatal("certificate did not enter its own queue")
	}
	sent := make(chan struct{})
	finished := make(chan struct{})
	transport.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(wire *beehivemodel.Message) error {
		if wire.GetID() != cert.GetID() {
			t.Errorf("wrong first write")
		}
		close(sent)
		return nil
	}).Times(1)
	go func() { defer close(finished); ns.sendBroadcasts() }()
	select {
	case <-sent:
	case <-time.After(time.Second):
		t.Fatal("certificate was not sent")
	}
	// Leave the certificate unacknowledged while the normal sender handles a Pod.
	pod := onDemandMessage(beehivemodel.UpdateOperation, "2", checkpointPod())
	enqueueAckMessage(ns.nodeMessagePool, pod)
	expectEdgeAck(t, ns, transport, pod)
	consumeOne(t, ns)
	ns.ReceiveMessageAck(cert.GetID())
	ns.broadcasts.queue.ShutDown()
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("worker shutdown")
	}
	for _, a := range api.Actions() {
		if a.GetResource().Resource != "objectsyncs" {
			t.Fatal(a)
		}
	}
	if len(ns.checkpointACKs) != 1 {
		t.Fatal("expected only a Pod checkpoint")
	}
	if ack := <-ns.checkpointACKs; ack.version != "2" || ack.record.UID != "cp" {
		t.Fatal("wrong ACK record")
	}
}

func TestBroadcastPacingByTransport(t *testing.T) {
	for _, tc := range []struct {
		name      string
		transport conn.Connection
		split     bool
	}{
		{"WebSocket", &conn.WSConnection{}, true},
		{"QUIC", &conn.QuicConnection{}, false},
		{"unknown", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newBroadcastSender(tc.transport, 20)
			if s.queue != nil {
				defer s.queue.ShutDown()
			}
			if (s.queue != nil) != tc.split {
				t.Fatalf("independent worker enabled = %v", s.queue != nil)
			}
			if s.limit.Limit() != 20 || s.limit.Burst() != 1 {
				t.Fatal("per-session rate cap lost")
			}
		})
	}
}

// Model a transport where returning from a write does not guarantee its
// delivery before the next write. Delay the upsert ACK while a delete for
// the same Secret is queued on the normal sender.
func TestUnorderedBroadcastWaitsForACKBeforeDelete(t *testing.T) {
	journal, secret := admittedBroadcast(t)
	ns, transport, _ := newCheckpointSession(t)
	ns.WithLegacyBroadcastJournal(&LegacyBroadcastConfig{
		Journal: journal, MessagesPerSecond: 20,
		Eligible: func(string) bool { return false },
	})
	message := func(op, rv string) *beehivemodel.Message {
		obj := secret.DeepCopy()
		obj.ResourceVersion = rv
		return beehivemodel.NewMessage("").SetResourceVersion(rv).
			BuildRouter(modules.EdgeControllerModuleName, edgeconst.GroupResource,
				"node/edge-1/default/secret/domain/miku-agent/domain.invalid", op).FillBody(obj)
	}
	upsert := message(beehivemodel.InsertOperation, "1")
	del := message(beehivemodel.DeleteOperation, "2")
	writes := make(chan string, 2)
	transport.EXPECT().WriteMessageAsync(gomock.Any()).DoAndReturn(func(m *beehivemodel.Message) error {
		writes <- m.GetID()
		if m.GetID() == del.GetID() {
			ns.ReceiveMessageAck(m.GetID())
		}
		return nil
	}).Times(2)
	done := make(chan struct{})
	go func() { defer close(done); ns.Start() }()
	defer func() { ns.OnReadTransportErr(); <-done }()
	enqueueAckMessage(ns.nodeMessagePool, upsert)
	select {
	case id := <-writes:
		if id != upsert.GetID() {
			t.Fatalf("unexpected first message %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upsert missing")
	}
	enqueueAckMessage(ns.nodeMessagePool, del)
	select {
	case <-writes:
		t.Fatal("delete was written while the broadcast was still in flight")
	case <-time.After(100 * time.Millisecond):
	}
	ns.ReceiveMessageAck(upsert.GetID())
	select {
	case id := <-writes:
		if id != del.GetID() {
			t.Fatalf("expected deletion, got %s", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("delete was not sent after ACK")
	}
}
