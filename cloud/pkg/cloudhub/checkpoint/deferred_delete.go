package checkpoint

import (
	"context"
	"sync"
	"time"

	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

const (
	deferredDeleteCapacity = 256
	deferredDeleteMaxAge   = time.Minute
	deferredDeleteRate     = 5
	deferredDeleteAttempts = 2
)

type deferredDelete struct {
	key             Key
	uid             types.UID
	resourceVersion string
	deadline        time.Time
}

type deferredDeleteQueue struct {
	jobs  chan deferredDelete
	start sync.Once
	mu    sync.Mutex // orders backlog metrics with queue operations and shutdown
}

// DeferAcknowledgedDelete queues a point cleanup after the edge has ACKed the
// delete and normal persistence has overflowed or exhausted its retry budget.
// The queue belongs to this replica, not the disconnected or replaced session.
func (s *Store) DeferAcknowledgedDelete(key Key, record Record) bool {
	if !s.Allows(key) || !IsOnDemandName(key.Name) || record.UID == "" || record.ResourceVersion == "" {
		return false
	}
	q := &s.deferredDeletes
	q.mu.Lock()
	defer q.mu.Unlock()
	if s.root.Err() != nil {
		return false
	}
	select {
	case q.jobs <- deferredDelete{key: key, uid: record.UID, resourceVersion: record.ResourceVersion, deadline: time.Now().Add(deferredDeleteMaxAge)}:
		monitor.ObjectSyncDeferredDeleteBacklog.Inc()
		monitor.ObjectSyncDeliveryEvents.WithLabelValues("deferred_delete_queued").Inc()
		q.start.Do(func() { go s.runDeferredDeletes() })
		return true
	default:
		monitor.ObjectSyncDeliveryEvents.WithLabelValues("deferred_delete_queue_full").Inc()
		return false
	}
}

func (s *Store) runDeferredDeletes() {
	q := &s.deferredDeletes
	defer func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		for len(q.jobs) != 0 {
			<-q.jobs
			monitor.ObjectSyncDeferredDeleteBacklog.Dec()
		}
	}()
	// These attempts use the same overall API budget as ordinary checkpoint
	// traffic, with a smaller rate so recovery cannot monopolize that budget.
	limiter := rate.NewLimiter(deferredDeleteRate, 1)
	for s.root.Err() == nil {
		select {
		case <-s.root.Done():
			return
		case job := <-q.jobs:
			result, err := s.cleanupDeferredDelete(job, limiter)
			q.mu.Lock()
			monitor.ObjectSyncDeferredDeleteBacklog.Dec()
			q.mu.Unlock()
			monitor.ObjectSyncDeliveryEvents.WithLabelValues(result).Inc()
			if err != nil && s.root.Err() == nil {
				klog.Warningf("deferred cleanup of acknowledged delete for checkpoint %s/%s (UID %s) stopped (%s): %v",
					job.key.Namespace, job.key.Name, job.uid, result, err)
			}
		}
	}
}

func (s *Store) cleanupDeferredDelete(job deferredDelete, limiter *rate.Limiter) (string, error) {
	ctx, cancel := context.WithDeadline(s.root, job.deadline)
	defer cancel()
	var err error
	for i := 0; i < deferredDeleteAttempts; i++ {
		if err := limiter.Wait(ctx); err != nil {
			return "deferred_delete_deadline", err
		}
		// Do not refresh preconditions for delayed work. A later delivery may
		// have updated the same checkpoint UID since the edge ACKed this delete.
		err = s.deleteCheckpoint(ctx, job.key, job.uid, job.resourceVersion)
		switch {
		case err == nil || missingCheckpoint(err, job.key):
			return "deferred_delete_succeeded", nil
		case apierrors.IsConflict(err):
			return "deferred_delete_conflict", err
		case Permanent(err):
			return "deferred_delete_failed", err
		}
	}
	return "deferred_delete_failed", err
}
