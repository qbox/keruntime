package certsync

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func TestLegacyJournalSharesManagedSecretIndex(t *testing.T) {
	kube := fake.NewSimpleClientset()
	secrets := informers.NewSharedInformerFactory(kube, 0).Core().V1().Secrets()
	stream := New(testCatalogNamespace, kube, secrets, WithSourceNamespaces([]string{"stream-sources"}))
	journal := NewLegacyBroadcastJournal("journal", "workload", kube, secrets, nil)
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
	if j.Admit(a) {
		t.Fatal("admitted before durable publication")
	}
	first := refresh(t, c)
	if !j.Admit(a) {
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
	if j.Admit(a) || !j.Admit(relabel) {
		t.Fatal("admitted the wrong route revision")
	}
	oldPlan := j.Revocations()
	var old LegacyBroadcastRevocation
	n := 0
	err := oldPlan.Visit(node, id, func(item LegacyBroadcastRevocation) error {
		old = item
		n++
		if !oldPlan.StillRetired(node, item) {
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
	if !oldPlan.StillRetired(node, old) {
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
		if !post.StillRetired("edge-first-join", r) {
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
					if !plan.StillRetired("edge-a", r) {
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
