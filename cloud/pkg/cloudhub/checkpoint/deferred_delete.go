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
	// At worst each job needs DELETE, GET, DELETE. Keep a full burst's
	// nominal token wait well below its age limit to leave API headroom.
	deferredDeleteCapacity = 128
	deferredDeleteMaxAge   = 4 * time.Minute
	deferredDeleteRate     = 5
	deferredDeleteAttempts = 2
)

type deferredDelete struct {
	key             Key
	uid             types.UID
	resourceVersion string
	confirmed       string
	deleteVersion   uint64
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
func (s *Store) DeferAcknowledgedDelete(key Key, record Record, sourceVersion string) bool {
	if !s.Allows(key) || !IsOnDemandName(key.Name) || record.UID == "" || record.ResourceVersion == "" {
		return false
	}
	deleteVersion, err := ParseVersion(sourceVersion)
	if err != nil {
		deleteVersion = 0
	}
	q := &s.deferredDeletes
	q.mu.Lock()
	defer q.mu.Unlock()
	if s.root.Err() != nil {
		return false
	}
	select {
	case q.jobs <- deferredDelete{
		key: key, uid: record.UID, resourceVersion: record.ResourceVersion,
		confirmed: record.Confirmed, deleteVersion: deleteVersion, deadline: time.Now().Add(deferredDeleteMaxAge),
	}:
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
		dropped := len(q.jobs)
		for i := 0; i < dropped; i++ {
			<-q.jobs
		}
		if dropped != 0 {
			monitor.ObjectSyncDeferredDeleteBacklog.Sub(float64(dropped))
			monitor.ObjectSyncDeliveryEvents.WithLabelValues("deferred_delete_dropped").Add(float64(dropped))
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
			if err != nil {
				if s.root.Err() != nil {
					result = "deferred_delete_dropped"
				} else {
					klog.Warningf("deferred cleanup of acknowledged delete for checkpoint %s/%s (UID %s) stopped (%s): %v",
						job.key.Namespace, job.key.Name, job.uid, result, err)
				}
			}
			monitor.ObjectSyncDeliveryEvents.WithLabelValues(result).Inc()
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
		err = s.deleteCheckpoint(ctx, job.key, job.uid, job.resourceVersion)
		switch {
		case err == nil || missingCheckpoint(err, job.key):
			return "deferred_delete_succeeded", nil
		case apierrors.IsConflict(err):
			if i+1 == deferredDeleteAttempts {
				return "deferred_delete_conflict", err
			}
			// Both the point GET and DELETE must pass the deferred limiter
			// and the Store's shared gate before reaching the API.
			if err := limiter.Wait(ctx); err != nil {
				return "deferred_delete_deadline", err
			}
			o, readErr := s.get(ctx, job.key)
			if missingCheckpoint(readErr, job.key) {
				return "deferred_delete_succeeded", nil
			}
			if readErr != nil {
				return "deferred_delete_failed", readErr
			}
			current, readErr := readRecord(o)
			if readErr != nil {
				return "deferred_delete_failed", readErr
			}
			if current.UID != job.uid {
				return "deferred_delete_superseded", nil
			}
			// A late ACK up to the delete's source version cannot make
			// the checkpoint live again. Don't erase progress beyond it.
			// Without a source version (e.g. orphan Pod delete), only
			// refresh the metadata CAS if the confirmed version is unchanged.
			confirmed, parseErr := ParseVersion(current.Confirmed)
			if job.deleteVersion != 0 && parseErr == nil {
				if confirmed > job.deleteVersion {
					return "deferred_delete_conflict", err
				}
			} else if current.Confirmed != job.confirmed {
				return "deferred_delete_conflict", err
			}
			job.resourceVersion = current.ResourceVersion
		case Permanent(err):
			return "deferred_delete_failed", err
		}
	}
	return "deferred_delete_failed", err
}
