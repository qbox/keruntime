package cloudhub

import (
	"context"
	"testing"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func TestPeriodicPodReplay(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge", Labels: map[string]string{constants.EdgeNodeLabel: "", "pilot": "yes", "term": "yes"}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pod", UID: "old"}, Spec: corev1.PodSpec{NodeName: n.Name},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{
			{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: metav1.NewTime(now.Add(-2 * time.Minute))},
			{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
		}}}
	kube := fake.NewSimpleClientset()
	core := informers.NewSharedInformerFactory(kube, 0).Core().V1()
	pool := common.InitNodeMessagePool(n.Name)
	defer pool.ShutDown()
	q := pool.AckMessageQueue
	local := pool
	c, err := newPodReadinessResync(core.Pods(), core.Nodes(), p.Namespace, func(node string) *common.NodeMessagePool {
		if node != n.Name {
			return nil
		}
		return local
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.queue.ShutDown()
	if c.periodic != nil {
		t.Fatal("periodic repair must be opt-in")
	}
	for _, raw := range []string{"", " ", "bad==!"} {
		if _, err := newPeriodicPodResync(c, raw); err == nil {
			t.Fatalf("accepted selector %q", raw)
		}
	}
	worker, err := newPeriodicPodResync(c, "pilot=yes")
	if err != nil {
		t.Fatal(err)
	}
	worker.now = func() time.Time { return now }
	worker.budget = rate.NewLimiter(rate.Inf, 1)
	putNode := func(node *corev1.Node) {
		t.Helper()
		if err := core.Nodes().Informer().GetStore().Update(node.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	putPod := func(pod *corev1.Pod) {
		t.Helper()
		if err := c.pods.GetStore().Update(pod.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	scan := func(want int) {
		t.Helper()
		worker.scan(ctx)
		if q.Len() != want {
			t.Fatalf("got %d queued, want %d", q.Len(), want)
		}
	}
	pop := func() interface{} {
		t.Helper()
		if q.Len() != 1 {
			t.Fatal("expected one replay")
		}
		item, _ := q.Get()
		q.Done(item)
		return item
	}
	putNode(n)
	for _, change := range []func(*corev1.Pod){
		func(x *corev1.Pod) { x.Namespace = "other" },
		func(x *corev1.Pod) { x.Spec.NodeName = "remote" },
		func(x *corev1.Pod) { x.UID = "" },
		func(x *corev1.Pod) { x.Status.Phase = corev1.PodPending },
		func(x *corev1.Pod) {
			x.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-119 * time.Second))
		},
		func(x *corev1.Pod) { x.Status.Conditions[0].LastTransitionTime = metav1.Time{} },
		func(x *corev1.Pod) { x.Status.Conditions[0].Status = corev1.ConditionTrue },
		func(x *corev1.Pod) { x.Status.Conditions[1].Status = corev1.ConditionFalse },
		func(x *corev1.Pod) { x.Spec.ReadinessGates = []corev1.PodReadinessGate{{ConditionType: "external"}} },
	} {
		x := p.DeepCopy()
		change(x)
		putPod(x)
		scan(0)
	}
	putPod(p)
	local = nil
	scan(0)
	local = pool
	other := n.DeepCopy()
	other.Status.Conditions[0].Status = corev1.ConditionUnknown
	putNode(other)
	scan(0)
	other = n.DeepCopy()
	delete(other.Labels, "pilot")
	putNode(other)
	scan(0)
	putNode(n)
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	worker.scan(stopped)
	if q.Len() != 0 {
		t.Fatal("queued after cancellation")
	}
	scan(1)
	// An overdue second pass while the first item is still queued coalesces.
	now = now.Add(time.Minute)
	scan(1)
	r := pop().(session.PodReadinessReplay)
	if r.Source.ReadinessPod(n.Name, r) == nil {
		t.Fatal("eligible Pod suppressed")
	}
	putNode(other)
	if r.Source.ReadinessPod(n.Name, r) != nil {
		t.Fatal("removed selector ignored")
	}
	putNode(n)
	replacement := p.DeepCopy()
	replacement.UID = "new"
	putPod(replacement)
	if r.Source.ReadinessPod(n.Name, r) != nil {
		t.Fatal("same name replacement replayed")
	}
	putPod(p)
	another := common.InitNodeMessagePool(n.Name)
	defer another.ShutDown()
	local = another
	if r.Source.ReadinessPod(n.Name, r) != nil {
		t.Fatal("old session retained")
	}
	local = pool
	fresh := p.DeepCopy()
	fresh.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now)
	putPod(fresh)
	if r.Source.ReadinessPod(n.Name, r) != nil {
		t.Fatal("new Ready transition replayed immediately")
	}
	scan(0)
	if len(worker.retries) != 0 {
		t.Fatal("cleared anomaly retained")
	}
	putPod(p)
	scan(1)
	pop()
	for _, minutes := range []int{1, 2, 4, 8, 8} {
		now = now.Add(time.Duration(minutes)*time.Minute - time.Second)
		scan(0)
		now = now.Add(time.Second)
		scan(1)
		pop()
	}
	stamp := metav1.NewTime(now.Add(-time.Minute))
	p.DeletionTimestamp = &stamp
	putPod(p)
	if worker.pool(n.Name, true) != nil {
		t.Fatal("termination selector required")
	}
	api := kube.CoreV1().Pods(p.Namespace)
	c.termination, err = newPodTerminationResync(c, api, "term=yes")
	if err != nil {
		t.Fatal(err)
	}
	noTerm := n.DeepCopy()
	delete(noTerm.Labels, "term")
	putNode(noTerm)
	if worker.pool(n.Name, true) != nil {
		t.Fatal("termination selector ignored")
	}
	putNode(n)
	if worker.overdue(p, now.Add(-time.Second)) {
		t.Fatal("deletion replayed too early")
	}
	// Termination must bypass the eight-minute readiness cooldown.
	scan(1)
	tr := pop().(session.PodTerminationReplay)
	check := func(want bool) {
		t.Helper()
		got, err := tr.Source.TerminatingPod(ctx, n.Name, pool, tr)
		if err != nil || (got != nil) != want {
			t.Fatalf("live check got %v,%v want %v", got, err, want)
		}
	}
	check(false)
	if _, err := api.Create(ctx, p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	check(true)
	putNode(other)
	check(false)
	putNode(n)
	later := metav1.NewTime(now.Add(time.Minute))
	p.DeletionTimestamp = &later
	if _, err := api.Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check(false)
	p.DeletionTimestamp = &stamp
	p.UID = "replacement"
	if _, err := api.Update(ctx, p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	check(false)
	p.DeletionTimestamp = nil
	p.Status.Conditions[0].Status = corev1.ConditionTrue
	putPod(p)
	scan(0)
	if len(worker.retries) != 0 {
		t.Fatal("stale retry state retained")
	}
}
