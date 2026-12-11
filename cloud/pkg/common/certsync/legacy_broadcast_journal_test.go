package certsync

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func TestLegacyJournalSharesManagedSecretIndex(t *testing.T) {
	kube := fake.NewSimpleClientset()
	secrets := informers.NewSharedInformerFactory(kube, 0).Core().V1().Secrets()
	stream := New(testCatalogNamespace, kube, secrets, WithSourceNamespaces([]string{"stream-sources"}))
	journal := NewLegacyBroadcastJournal("journal", "workload", 0, kube, secrets, nil)
	if journal.controller.routeLimit != 0 {
		t.Fatal("legacy delivery should not have an implicit route quota")
	}
	if !stream.indexed || !journal.controller.indexed {
		t.Fatal("both controllers must use the shared managed Secret index")
	}
}

func TestLegacyJournalOnlyReplaysExactKeylessRetirement(t *testing.T) {
	const node = "edge-a"
	ctx := context.Background()
	a := certificate("cert", "miku-agent", "old.example", "first-uid", "1")
	kube := fake.NewSimpleClientset(a)
	options := []Option{func(c *Controller) { c.historyOnly = true }}
	c, informerStore := testControllerWithOptions(kube, options, a)
	j := &LegacyBroadcastJournal{controller: c, sourceNS: a.Namespace}
	if j.Admission(a) == LegacyBroadcastAdmitted {
		t.Fatal("admitted before durable publication")
	}
	first := refresh(t, c)
	if j.Admission(a) != LegacyBroadcastAdmitted {
		t.Fatal("first broadcast not admitted")
	}
	id := SourceID{Namespace: a.Namespace, Name: a.Name}
	if err := first.DeliverNodeSource(node, id, true, func(*beehivemodel.Message) error {
		t.Fatal("a history-only snapshot cannot deliver a Secret")
		return nil
	}); err == nil {
		t.Fatal("history-only plan did not reject payload delivery")
	}

	relabel := a.DeepCopy()
	relabel.Labels[constants.Domain] = "new.example"
	relabel.ResourceVersion = "2"
	revise(t, kube, informerStore, relabel)
	refresh(t, c)
	if j.Admission(a) == LegacyBroadcastAdmitted || j.Admission(relabel) != LegacyBroadcastAdmitted {
		t.Fatal("admitted the wrong route revision")
	}
	oldPlan := j.Revocations()
	var old LegacyBroadcastRevocation
	n := 0
	err := oldPlan.Visit(node, id, func(item LegacyBroadcastRevocation) error {
		old = item
		n++
		if oldPlan.Admission(node, item) != LegacyBroadcastAdmitted {
			t.Fatal("old suffix not eligible for deletion")
		}
		return item.Message(node, func(msg *beehivemodel.Message) error {
			secret := msg.GetContent().(*corev1.Secret)
			if msg.GetOperation() != beehivemodel.DeleteOperation ||
				!strings.HasSuffix(msg.GetResource(), "/miku-agent/old.example") ||
				secret.Kind != "" || len(secret.Data) != 0 || len(secret.StringData) != 0 {
				t.Fatal("revocation could change unrelated metadata or disclose keys")
			}
			return nil
		})
	})
	if err != nil || n != 1 {
		t.Fatalf("got %d revocations: %v", n, err)
	}
	// Losing the cached Secret temporarily does not supersede its pending delete.
	if err := informerStore.Delete(relabel); err != nil {
		t.Fatal(err)
	}
	if got := oldPlan.Admission(node, old); got != LegacyBroadcastPending {
		t.Fatalf("expected to retry while the informer lacks the source, got %v", got)
	}
	if err := informerStore.Add(relabel); err != nil {
		t.Fatal(err)
	}
	if oldPlan.Admission(node, old) != LegacyBroadcastAdmitted {
		t.Fatal("revocation did not resume at the same revision after informer recovery")
	}
	// Reusing a suffix must fence a deletion captured before the informer
	// update was reconciled, including on another delivery worker.
	reuse := a.DeepCopy()
	reuse.ResourceVersion = "3"
	revise(t, kube, informerStore, reuse)
	if got := oldPlan.Admission(node, old); got != LegacyBroadcastPending {
		t.Fatalf("revocation with an unconfirmed informer change should wait, got %v", got)
	}
	refresh(t, c)
	if got := oldPlan.Admission(node, old); got != LegacyBroadcastSuperseded {
		t.Fatalf("expected the published route change to supersede the revocation, got %v", got)
	}

	if err := kube.CoreV1().Secrets(a.Namespace).Delete(ctx, a.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	// No old in-memory state or ACKs survive. The new CloudCore knows both
	// retired suffixes by reading the same durable catalog.
	restarted, _ := testControllerWithOptions(kube, options)
	journal := &LegacyBroadcastJournal{controller: restarted, sourceNS: a.Namespace}
	refresh(t, restarted)
	post := journal.Revocations()
	seen := 0
	if err := post.Visit("edge-first-join", id, func(r LegacyBroadcastRevocation) error {
		if post.Admission("edge-first-join", r) != LegacyBroadcastAdmitted {
			t.Fatal("lost offline revocation after CloudCore restart")
		}
		seen++
		return nil
	}); err != nil || seen != 2 {
		t.Fatalf("restart emitted %d retired suffixes: %v", seen, err)
	}
	maps, err := kube.CoreV1().ConfigMaps(testCatalogNamespace).List(ctx, metav1.ListOptions{})
	if err != nil || len(maps.Items) > 3 {
		t.Fatalf("journal should be route-sized: %v", err)
	}
	for _, item := range maps.Items {
		for _, data := range item.Data {
			if strings.Contains(data, "test-private-key") {
				t.Fatal("key material was persisted to the history")
			}
		}
	}
}

func TestLegacyJournalDoesNotCoverOrdinaryOrDirectedSecrets(t *testing.T) {
	j := &LegacyBroadcastJournal{sourceNS: "certificates"}
	a := certificate("a", legacyBroadcastApp, "domain", "uid", "1")
	for _, candidate := range []*corev1.Secret{
		certificate("a", legacyBroadcastApp, "domain", "uid", "1", ""),
		certificate("a", legacyBroadcastApp, "domain", "uid", "1", "edge-a"),
		certificate("a", "other-app", "domain", "uid", "1"),
		certificate("a", legacyBroadcastApp, "", "uid", "1"),
	} {
		if j.Covers(candidate) {
			t.Fatal("journal incorrectly covered an ordinary or directed Secret")
		}
	}
	if !j.Covers(a) {
		t.Fatal("broadcast test fixture not recognized")
	}
}

func TestLegacyJournalIncompleteReplacementRevokesOnlyAnOldUID(t *testing.T) {
	for _, tc := range []struct {
		name        string
		replacement string
		want        int
	}{
		{"incomplete rotation keeps valid binding", "first-uid", 0},
		{"incomplete replacement revokes former UID", "second-uid", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := certificate("cert", legacyBroadcastApp, "same.invalid", "first-uid", "1")
			kube := fake.NewSimpleClientset(a)
			options := []Option{func(c *Controller) { c.historyOnly = true }}
			c, store := testControllerWithOptions(kube, options, a)
			refresh(t, c)
			replacement := certificate(a.Name, legacyBroadcastApp, "same.invalid", tc.replacement, "2")
			replacement.Data = nil
			revise(t, kube, store, replacement)
			refresh(t, c)
			restarted, _ := testControllerWithOptions(kube, options, replacement)
			refresh(t, restarted)
			for _, controller := range []*Controller{c, restarted} {
				j := &LegacyBroadcastJournal{controller: controller, sourceNS: a.Namespace}
				plan := j.Revocations()
				got := 0
				if err := plan.Visit("edge-a", SourceID{Namespace: a.Namespace, Name: a.Name}, func(r LegacyBroadcastRevocation) error {
					got++
					if plan.Admission("edge-a", r) != LegacyBroadcastAdmitted {
						t.Fatal("replacement kept an obsolete route live")
					}
					return nil
				}); err != nil || got != tc.want {
					t.Fatalf("got %d revocations, want %d: %v", got, tc.want, err)
				}
			}
		})
	}
}

func TestLegacyJournalDistinguishesInformerLagAndSupersededRouting(t *testing.T) {
	a := certificate("cert", legacyBroadcastApp, "app.invalid", "uid", "8")
	kube := fake.NewSimpleClientset(a)
	c, store := testControllerWithOptions(kube, []Option{func(c *Controller) { c.historyOnly = true }}, a)
	j := &LegacyBroadcastJournal{controller: c, sourceNS: a.Namespace}
	future := a.DeepCopy()
	future.ResourceVersion = "10"
	if got := j.Admission(future); got != LegacyBroadcastPending {
		t.Fatalf("watch lag was incorrectly treated as a superseded update: %v", got)
	}
	refresh(t, c)
	directed := certificate(a.Name, legacyBroadcastApp, "app.invalid", "uid", "9", "edge-other")
	revise(t, kube, store, directed)
	if got := j.Admission(a); got != LegacyBroadcastSuperseded {
		t.Fatalf("newer observed directed routing should supersede the old broadcast before another journal refresh: %v", got)
	}
}

func TestLegacyJournalFullBucketIsNotOrdinaryPending(t *testing.T) {
	ctx := context.Background()
	first := certificate("cert", legacyBroadcastApp, "old.invalid", "old-uid", "1")
	var next *corev1.Secret
	for i := 0; ; i++ {
		next = certificate(fmt.Sprintf("next-%d", i), legacyBroadcastApp, "new.invalid", "new-uid", "2")
		if stateOf(first).route.bucket() == stateOf(next).route.bucket() {
			break
		}
	}
	kube := fake.NewSimpleClientset(first)
	informer := informers.NewSharedInformerFactory(kube, 0).Core().V1().Secrets()
	var status LegacyBroadcastJournalStatus
	journal := NewLegacyBroadcastJournal(testCatalogNamespace, first.Namespace, catalogBuckets, kube, informer,
		func(s LegacyBroadcastJournalStatus) { status = s }) // One route per bucket.
	if err := informer.Informer().GetStore().Add(first); err != nil {
		t.Fatal(err)
	}
	refresh(t, journal.controller)
	if _, err := kube.CoreV1().Secrets(next.Namespace).Create(ctx, next, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := informer.Informer().GetStore().Add(next); err != nil {
		t.Fatal(err)
	}
	if _, ok := journal.controller.refresh(ctx).(catalogQuotaError); !ok {
		t.Fatal("a second route in the same bucket should hit quota")
	}
	if journal.Admission(first) != LegacyBroadcastAdmitted {
		t.Fatal("reaching quota should not block an existing route")
	}
	if got := journal.Admission(next); got != LegacyBroadcastQuotaBlocked {
		t.Error("a full bucket was reported as ordinary pending")
	}
	if want := (LegacyBroadcastJournalStatus{Healthy: true, QuotaBlocked: true, Routes: 1}); status != want {
		t.Fatalf("quota must be distinct from a refresh failure: got %+v want %+v", status, want)
	}
	newRV := next.DeepCopy()
	newRV.ResourceVersion = "3"
	revise(t, kube, informer.Informer().GetStore(), newRV)
	if journal.Admission(newRV) != LegacyBroadcastQuotaBlocked {
		t.Fatal("a new resourceVersion on the same full route fell back to fast pending")
	}

	// An explicitly unlimited journal still reports growth, even after the
	// original route is retired and no longer refers to a live Secret.
	journal.controller.routeLimit = 0
	if err := kube.CoreV1().Secrets(first.Namespace).Delete(ctx, first.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := informer.Informer().GetStore().Delete(first); err != nil {
		t.Fatal(err)
	}
	refresh(t, journal.controller)
	if want := (LegacyBroadcastJournalStatus{Healthy: true, Routes: 2}); status != want {
		t.Fatalf("unlimited journal should count durable history, not live Secrets: got %+v want %+v", status, want)
	}
	kube.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, fmt.Errorf("catalog unavailable")
	})
	if err := journal.controller.refresh(ctx); err == nil {
		t.Fatal("expected a real journal failure")
	}
	if want := (LegacyBroadcastJournalStatus{Routes: 2}); status != want {
		t.Fatalf("real failure must disable health and keep the last verified count: got %+v want %+v", status, want)
	}
}

func TestLegacyJournalConfirmedDeletionDoesNotDiscardNewerUpsert(t *testing.T) {
	ctx := context.Background()
	first := certificate("cert", legacyBroadcastApp, "old.invalid", "old-uid", "8")
	kube := fake.NewSimpleClientset(first)
	c, store := testControllerWithOptions(kube, []Option{func(c *Controller) { c.historyOnly = true }}, first)
	j := &LegacyBroadcastJournal{controller: c, sourceNS: first.Namespace}
	refresh(t, c)
	if err := store.Delete(first); err != nil {
		t.Fatal(err)
	}
	if got := j.Admission(first); got != LegacyBroadcastPending {
		t.Fatalf("informer NotFound alone is not proof of deletion: %v", got)
	}
	if err := kube.CoreV1().Secrets(first.Namespace).Delete(ctx, first.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	kube.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.ListAction).GetListRestrictions().Fields.String() != "metadata.name=cert" {
			return false, nil, nil
		}
		return true, &corev1.SecretList{ListMeta: metav1.ListMeta{ResourceVersion: "10"}}, nil
	})
	refresh(t, c)
	old := first.DeepCopy()
	old.ResourceVersion = "9" // This upsert was not admitted before deletion.
	if got := j.Admission(old); got != LegacyBroadcastSuperseded {
		t.Errorf("confirmed deletion should retire the queued old version: %v", got)
	}
	newer := certificate(first.Name, legacyBroadcastApp, "new.invalid", "new-uid", "11")
	if got := j.Admission(newer); got != LegacyBroadcastPending {
		t.Fatalf("recreated Secret ahead of the informer was superseded: %v", got)
	}
	if _, err := kube.CoreV1().Secrets(newer.Namespace).Create(ctx, newer, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(newer); err != nil {
		t.Fatal(err)
	}
	refresh(t, c)
	if j.Admission(newer) != LegacyBroadcastAdmitted {
		t.Fatal("replacement did not resume delivery")
	}
}

func TestLegacyJournalCASRetryPreservesAuthoritativeAbsence(t *testing.T) {
	ctx := context.Background()
	old := certificate("retired", legacyBroadcastApp, "old.invalid", "old-uid", "8")
	kube := fake.NewSimpleClientset(old)
	c, store := testControllerWithOptions(kube, []Option{func(c *Controller) { c.historyOnly = true }}, old)
	journal := &LegacyBroadcastJournal{controller: c, sourceNS: old.Namespace}
	refresh(t, c)
	if err := store.Delete(old); err != nil {
		t.Fatal(err)
	}
	if err := kube.CoreV1().Secrets(old.Namespace).Delete(ctx, old.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	next := certificate("new", legacyBroadcastApp, "new.invalid", "new-uid", "10")
	if err := store.Add(next); err != nil {
		t.Fatal(err)
	}
	if _, err := kube.CoreV1().Secrets(next.Namespace).Create(ctx, next, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	confirmations := 0
	kube.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.ListAction).GetListRestrictions().Fields.String() != "metadata.name=retired" {
			return false, nil, nil
		}
		confirmations++
		return true, &corev1.SecretList{ListMeta: metav1.ListMeta{ResourceVersion: "11"}}, nil
	})
	conflicts := 0
	once := func(action k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts != 0 {
			return false, nil, nil
		}
		conflicts++
		return true, nil, apierrors.NewConflict(action.GetResource().GroupResource(), "catalog shard", fmt.Errorf("retry"))
	}
	kube.PrependReactor("create", "configmaps", once)
	kube.PrependReactor("update", "configmaps", once)
	refresh(t, c)
	if conflicts != 1 || confirmations != 1 {
		t.Fatalf("retry did not exercise confirmation reuse: conflicts=%d, confirmations=%d", conflicts, confirmations)
	}
	if journal.Admission(old) != LegacyBroadcastSuperseded {
		t.Fatal("CAS retry discarded the authoritative deletion bound")
	}
	refresh(t, c)
	if confirmations != 1 {
		t.Fatalf("settled deletion was re-read after CAS retry: %d", confirmations)
	}
}
