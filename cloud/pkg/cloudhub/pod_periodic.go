package cloudhub

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

const (
	periodicScanInterval = time.Minute
	periodicMaxDelay     = 8 * time.Minute
)

type periodicPodResync struct {
	owner    *podReadinessResync
	selector labels.Selector
	budget   *rate.Limiter
	now      func() time.Time
	// Owned by the single scan worker. Drop entries once the anomaly clears.
	retries map[types.UID]periodicRetry
}

type periodicRetry struct {
	deleting bool
	next     time.Time
	delay    time.Duration
}

func newPeriodicPodResync(owner *podReadinessResync, raw string) (*periodicPodResync, error) {
	sel, err := labels.Parse(raw)
	if err != nil || sel.Empty() {
		return nil, fmt.Errorf("invalid or empty periodic Pod replay selector %q", raw)
	}
	return &periodicPodResync{owner: owner, selector: sel, budget: rate.NewLimiter(5, 2), now: time.Now}, nil
}

func (c *periodicPodResync) run(ctx context.Context) {
	wait.UntilWithContext(ctx, c.scan, periodicScanInterval)
}

func (c *periodicPodResync) pool(node string, deleting bool) *common.NodeMessagePool {
	n, err := c.owner.nodes.Get(node)
	if err != nil || !readyEdgeNode(n) || !c.selector.Matches(labels.Set(n.Labels)) {
		return nil
	}
	if deleting {
		if c.owner.termination == nil {
			return nil
		}
		return c.owner.termination.pool(node)
	}
	return c.owner.poolFor(node)
}

func (c *periodicPodResync) overdue(p *corev1.Pod, now time.Time) bool {
	if p == nil || p.Namespace != c.owner.namespace || p.Spec.NodeName == "" || p.UID == "" {
		return false
	}
	if p.DeletionTimestamp != nil {
		// deletionTimestamp already includes the grace period. Allow an
		// additional minute for normal termination and status propagation.
		return !now.Before(p.DeletionTimestamp.Add(time.Minute))
	}
	if !c.owner.needsResync(p) {
		return false
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return !cond.LastTransitionTime.IsZero() && !now.Before(cond.LastTransitionTime.Add(2*time.Minute))
		}
	}
	return false
}

func (c *periodicPodResync) scan(ctx context.Context) {
	next := make(map[types.UID]periodicRetry)
	now := c.now()
	for _, obj := range c.owner.pods.GetStore().List() {
		if ctx.Err() != nil {
			return
		}
		p := obj.(*corev1.Pod)
		if !c.overdue(p, now) {
			continue
		}
		node, deleting := p.Spec.NodeName, p.DeletionTimestamp != nil
		pool := c.pool(node, deleting)
		if pool == nil {
			continue
		}
		retry := c.retries[p.UID]
		if retry.deleting != deleting {
			retry = periodicRetry{deleting: deleting}
		}
		if now.Before(retry.next) {
			next[p.UID] = retry
			continue
		}
		if c.budget.Wait(ctx) != nil {
			return
		}
		if c.pool(node, deleting) != pool {
			continue
		}
		source := periodicSource{c, pool}
		if deleting {
			pool.AckMessageQueue.Add(session.PodTerminationReplay{Source: source, Namespace: p.Namespace, Name: p.Name, UID: p.UID})
			monitor.ObjectSyncDeliveryEvents.WithLabelValues("periodic_termination_candidate").Inc()
		} else {
			pool.AckMessageQueue.Add(session.PodReadinessReplay{Source: source, Namespace: p.Namespace, Name: p.Name, UID: p.UID})
			monitor.ObjectSyncDeliveryEvents.WithLabelValues("periodic_readiness_candidate").Inc()
		}
		if retry.delay == 0 {
			retry.delay = periodicScanInterval
		} else if retry.delay < periodicMaxDelay {
			retry.delay *= 2
		}
		retry.next = c.now().Add(retry.delay)
		next[p.UID] = retry
	}
	c.retries = next
}

// This comparable queue key coalesces scans for a given session and UID.
// Recheck ownership and opt-in on the sender, including every ACK retry.
type periodicSource struct {
	controller *periodicPodResync
	pool       *common.NodeMessagePool
}

func (s periodicSource) ReadinessPod(node string, r session.PodReadinessReplay) *corev1.Pod {
	c := s.controller
	p := c.owner.ReadinessPod(node, r)
	if !c.overdue(p, c.now()) || c.pool(node, false) != s.pool {
		return nil
	}
	return p
}

func (s periodicSource) TerminatingPod(ctx context.Context, node string, pool *common.NodeMessagePool, r session.PodTerminationReplay) (*corev1.Pod, error) {
	c := s.controller
	if pool != s.pool || c.pool(node, true) != pool {
		return nil, nil
	}
	p, err := c.owner.termination.TerminatingPod(ctx, node, pool, r)
	if err != nil || !c.overdue(p, c.now()) || c.pool(node, true) != pool {
		return nil, err
	}
	return p, nil
}
