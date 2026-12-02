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
	maxCertificateAttemptsPerSource = 5
	maxCertificateRetriesPerPass    = 4
	certificateRecoveryBatch        = 8
	certificateRecoveryDelay        = time.Minute
)

var errCertificateRecoveryYield = errors.New("certificate recovery batch complete")

type certificateSourceScan interface {
	Revision() uint64
	VisitNodeSources(node string, since, through uint64, after certsync.SourceID, visit func(certsync.SourceID) error) error
}

type certificateRetry struct {
	due      time.Time
	delay    time.Duration
	attempts int
}

// certificateReplay keeps normal delivery independent of repeated failures. The
// retry set is bounded. Overflow (or a source exhausting its retry budget)
// schedules a slower repair scan of current desired state instead of forgetting
// unacknowledged deletions or blocking future revisions.
type certificateReplay struct {
	scanned      uint64
	failed       map[certsync.SourceID]certificateRetry
	recoverAt    time.Time
	recoverUntil uint64
	recoverAfter certsync.SourceID
}

func (r *certificateReplay) reconcile(ctx context.Context, node string, plan certificateSourceScan,
	now func() time.Time, deliver func(certsync.SourceID) error, reportDegraded func()) error {
	deferRepair := func() {
		if r.recoverAt.IsZero() {
			r.recoverAt = now().Add(certificateRecoveryDelay)
			reportDegraded()
		}
	}
	attempt := func(id certsync.SourceID) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := deliver(id); err == nil {
			delete(r.failed, id)
		} else if ctx.Err() == nil {
			// A temporary loss of authorization is not a source failure. Stop
			// this pass so eligibility is checked before any more delivery.
			if errors.Is(err, errCertificateIneligible) {
				return err
			}
			retry, exists := r.failed[id]
			if (!exists && len(r.failed) >= maxCertificateRetriesPerSession) || retry.attempts+1 >= maxCertificateAttemptsPerSource {
				delete(r.failed, id)
				deferRepair()
				return nil
			}
			delay := 2 * retry.delay
			if delay < certificateRetryBase {
				delay = certificateRetryBase
			} else if delay > certificateRetryMax {
				delay = certificateRetryMax
			}
			if r.failed == nil {
				r.failed = make(map[certsync.SourceID]certificateRetry)
			}
			r.failed[id] = certificateRetry{due: now().Add(delay), delay: delay, attempts: retry.attempts + 1}
		}
		return ctx.Err()
	}

	latest := plan.Revision()
	if latest > r.scanned {
		if err := plan.VisitNodeSources(node, r.scanned, latest, certsync.SourceID{}, func(id certsync.SourceID) error {
			if _, pending := r.failed[id]; pending {
				return nil // The bounded retry will read the latest plan.
			}
			return attempt(id)
		}); err != nil {
			return err
		}
		r.scanned = latest
	}

	retried := 0
	for id, retry := range r.failed {
		if !retry.due.After(now()) {
			if err := attempt(id); err != nil {
				return err
			}
			retried++
			if retried >= maxCertificateRetriesPerPass {
				break
			}
		}
	}

	if r.recoverUntil == 0 {
		if r.recoverAt.IsZero() || r.recoverAt.After(now()) {
			return nil
		}
		r.recoverAt = time.Time{}
		r.recoverUntil = latest
	}
	visited := 0
	err := plan.VisitNodeSources(node, 0, r.recoverUntil, r.recoverAfter, func(id certsync.SourceID) error {
		if visited >= certificateRecoveryBatch {
			return errCertificateRecoveryYield
		}
		if _, pending := r.failed[id]; !pending {
			if err := attempt(id); err != nil {
				return err
			}
		}
		r.recoverAfter = id
		visited++
		return nil
	})
	if err == nil {
		r.recoverUntil = 0
		r.recoverAfter = certsync.SourceID{}
	} else if err == errCertificateRecoveryYield {
		return nil
	}
	return err
}
