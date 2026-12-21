package cloudhub

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func TestPendingScanAndSessionFence(t *testing.T) {
	ctx := context.Background()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "default", UID: "one", CreationTimestamp: metav1.NewTime(time.Now().Add(-5 * time.Minute))}, Spec: corev1.PodSpec{NodeName: "edge"}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	k := fake.NewSimpleClientset(p)
	f := informers.NewSharedInformerFactory(k, 0).Core().V1()
	pool := common.InitNodeMessagePool("edge")
	defer pool.ShutDown()
	var active *common.NodeMessagePool
	owner, err := newPodReadinessResync(f.Pods(), f.Nodes(), "default", func(string) *common.NodeMessagePool { return active })
	if err != nil {
		t.Fatal(err)
	}
	defer owner.queue.ShutDown()
	if owner.pending != nil {
		t.Fatal("must be explicitly enabled")
	}
	c, err := newPendingPodResync(owner, k.CoreV1().Pods("default"), "pilot=yes")
	if err != nil {
		t.Fatal(err)
	}
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge", Labels: map[string]string{constants.EdgeNodeLabel: ""}}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}}}
	putNode := func() {
		if err := f.Nodes().Informer().GetStore().Update(n.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}
	putNode()
	other := p.DeepCopy()
	other.Namespace = "other"
	for _, x := range []*corev1.Pod{p, other} {
		if err := owner.pods.GetStore().Add(x); err != nil {
			t.Fatal(err)
		}
	}
	c.scan(ctx)
	active = pool
	c.scan(ctx)
	n.Labels["pilot"] = "yes"
	n.Status.Conditions[0].Status = corev1.ConditionFalse
	putNode()
	c.scan(ctx)
	if pool.AckMessageQueue.Len() != 0 {
		t.Fatal("queued work outside selector or on unready node")
	}
	n.Status.Conditions[0].Status = corev1.ConditionTrue
	putNode()
	c.scan(ctx)
	c.scan(ctx)
	if pool.AckMessageQueue.Len() != 1 {
		t.Fatal("scan did not coalesce per session and UID")
	}
	item, _ := pool.AckMessageQueue.Get()
	defer pool.AckMessageQueue.Done(item)
	r := item.(session.PendingPodReplay)
	if pod, err := c.PendingPod(ctx, "edge", pool, r); err != nil || pod == nil {
		t.Fatal("live check rejected", err)
	}
	active = nil
	if pod, err := c.PendingPod(ctx, "edge", pool, r); err != nil || pod != nil {
		t.Fatal("session handoff replayed stale work")
	}
	active = pool
	next := p.DeepCopy()
	next.UID = "different"
	if _, err := k.CoreV1().Pods("default").Update(ctx, next, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if pod, err := c.PendingPod(ctx, "edge", pool, r); err != nil || pod != nil {
		t.Fatal("replacement was replayed")
	}
}
