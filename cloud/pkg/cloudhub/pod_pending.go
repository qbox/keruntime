package cloudhub

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

const pendingScanInterval = 30 * time.Second

type pendingPodResync struct {
	owner    *podReadinessResync
	pods     typedcore.PodInterface
	selector labels.Selector
	budget   *rate.Limiter
}

func newPendingPodResync(owner *podReadinessResync, pods typedcore.PodInterface, raw string) (*pendingPodResync, error) {
	sel, err := labels.Parse(raw)
	if err != nil || sel.Empty() {
		return nil, fmt.Errorf("invalid or empty pending Pod replay selector %q", raw)
	}
	return &pendingPodResync{owner: owner, pods: pods, selector: sel, budget: rate.NewLimiter(10, 2)}, nil
}

func (c *pendingPodResync) pool(node string) *common.NodeMessagePool {
	n, err := c.owner.nodes.Get(node)
	if err != nil || !readyEdgeNode(n) || !c.selector.Matches(labels.Set(n.Labels)) {
		return nil
	}
	return c.owner.poolFor(node)
}

func (c *pendingPodResync) run(ctx context.Context) {
	wait.UntilWithContext(ctx, c.scan, pendingScanInterval)
}

// The Pod informer is the source of work. In particular a lost first
// delivery has no ObjectSync to enumerate. Only the session owner queues it.
func (c *pendingPodResync) scan(ctx context.Context) {
	now := time.Now()
	for _, obj := range c.owner.pods.GetStore().List() {
		pod := obj.(*corev1.Pod)
		if pod.Namespace != c.owner.namespace || !session.PendingWithoutStatus(pod, now) {
			continue
		}
		h := pod.Spec.NodeName
		pool := c.pool(h)
		if pool == nil {
			continue
		}
		if c.budget.Wait(ctx) != nil {
			return
		}
		if c.pool(h) != pool {
			continue
		}
		pool.AckMessageQueue.Add(session.PendingPodReplay{Source: c, Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID})
		monitor.ObjectSyncDeliveryEvents.WithLabelValues("pending_pod_candidate").Inc()
	}
}

// Revalidate both the current API object and the receiving session. Never
// turn a delayed replay into delivery of a same-name replacement.
func (c *pendingPodResync) PendingPod(ctx context.Context, node string, pool *common.NodeMessagePool, r session.PendingPodReplay) (*corev1.Pod, error) {
	if pool == nil || r.Namespace != c.owner.namespace || c.pool(node) != pool {
		return nil, nil
	}
	p, err := c.pods.Get(ctx, r.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !r.Matches(node, p) || c.pool(node) != pool {
		return nil, nil
	}
	return p, nil
}
