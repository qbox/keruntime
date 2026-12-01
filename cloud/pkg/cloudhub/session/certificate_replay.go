package session

import (
	"context"
	"errors"
	"time"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
)

const (
	certificateRetryBase            = 5 * time.Second
	certificateRetryMax             = time.Minute
	maxCertificateRetriesPerSession = 32
)

var errCertificateRetryQueueFull = errors.New("certificate source retry queue is full")

type certificateSourceScan interface {
	Revision() uint64
	VisitSources(since, through uint64, after certsync.SourceID, visit func(certsync.SourceID) error) error
}

type certificateRetry struct {
	due   time.Time
	delay time.Duration
}

// certificateReplay tracks a scalar scan position plus a bounded set of failed
// sources. Successfully ACKed sources do not need to be replayed to retry an
// unrelated failure. A new connection starts from revision zero.
type certificateReplay struct {
	scanned, through uint64
	after            certsync.SourceID
	failed           map[certsync.SourceID]certificateRetry
}

func (r *certificateReplay) reconcile(ctx context.Context, plan certificateSourceScan, now func() time.Time, deliver func(certsync.SourceID) error) error {
	if r.failed == nil {
		r.failed = make(map[certsync.SourceID]certificateRetry)
	}
	attempt := func(id certsync.SourceID) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := deliver(id); err == nil {
			delete(r.failed, id)
		} else if ctx.Err() == nil {
			delay := 2 * r.failed[id].delay
			if delay < certificateRetryBase {
				delay = certificateRetryBase
			} else if delay > certificateRetryMax {
				delay = certificateRetryMax
			}
			r.failed[id] = certificateRetry{due: now().Add(delay), delay: delay}
		}
		return ctx.Err()
	}
	for id, retry := range r.failed {
		if !retry.due.After(now()) {
			// Always retry the latest desired state of this source.
			if err := attempt(id); err != nil {
				return err
			}
		}
	}

	if r.through == 0 {
		if plan.Revision() <= r.scanned {
			return nil
		}
		r.through = plan.Revision()
	}
	err := plan.VisitSources(r.scanned, r.through, r.after, func(id certsync.SourceID) error {
		if _, pending := r.failed[id]; !pending {
			if len(r.failed) >= maxCertificateRetriesPerSession {
				return errCertificateRetryQueueFull
			}
			if err := attempt(id); err != nil {
				return err
			}
		}
		r.after = id
		return nil
	})
	if err == nil {
		r.scanned = r.through
		r.through = 0
		r.after = certsync.SourceID{}
	} else if err == errCertificateRetryQueueFull {
		// Keep this cursor to resume as soon as retries free up capacity.
		return nil
	}
	return err
}
