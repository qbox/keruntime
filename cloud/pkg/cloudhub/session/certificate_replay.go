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
	certificateReadyBatch           = 512
	certificateScanBatch            = 64
	certificateRecoveryDelay        = time.Minute
)

var (
	errCertificateScanYield     = errors.New("certificate primary batch complete")
	errCertificateRecoveryYield = errors.New("certificate recovery batch complete")
	errCertificateWindowEnd     = errors.New("certificate recovery window complete")
)

type certificateSourceScan interface {
	Revision() uint64
	SourceRevision(certsync.SourceID) uint64
	VisitNodeSources(node string, since, through uint64, after certsync.SourceID, visit func(certsync.SourceID) error) error
}

type certificateRetry struct {
	due      time.Time
	delay    time.Duration
	attempts int
}

// A window bounds a sweep by both revision and source key. A single failed
// source needs exactly one visit, even during an initial replay. Multiple
// deferrals may include unaffected sources between them, but the per-session
// cost in memory stays constant regardless of catalog size.
type certificateWindow struct {
	since, through uint64
	first, last    certsync.SourceID
}

func sourceBefore(a, b certsync.SourceID) bool {
	return a.Namespace < b.Namespace || (a.Namespace == b.Namespace && a.Name < b.Name)
}

func (w *certificateWindow) include(id certsync.SourceID, revision uint64) {
	if revision == 0 {
		return
	}
	if w.through == 0 || revision-1 < w.since {
		w.since = revision - 1
	}
	if w.through == 0 || sourceBefore(id, w.first) {
		w.first = id
	}
	if w.through == 0 || sourceBefore(w.last, id) {
		w.last = id
	}
	if revision > w.through {
		w.through = revision
	}
}

type certificateSweep struct {
	pending, active certificateWindow
	after           certsync.SourceID
}

func (s *certificateSweep) start() {
	if s.active.through == 0 {
		s.active, s.pending = s.pending, certificateWindow{}
	}
}

func (s *certificateSweep) run(node string, plan certificateSourceScan, batch int, attempt func(certsync.SourceID) error) error {
	window := s.active
	if window.through == 0 {
		return nil
	}
	if s.after == (certsync.SourceID{}) {
		if rev := plan.SourceRevision(window.first); rev > window.since && rev <= window.through {
			if err := attempt(window.first); err != nil {
				return err
			}
			batch--
		}
		s.after = window.first
	}
	if sourceBefore(s.after, window.last) {
		err := plan.VisitNodeSources(node, window.since, window.through, s.after, func(id certsync.SourceID) error {
			if sourceBefore(window.last, id) {
				return errCertificateWindowEnd
			}
			if batch == 0 {
				return errCertificateRecoveryYield
			}
			if err := attempt(id); err != nil {
				return err
			}
			batch--
			s.after = id
			return nil
		})
		if err == errCertificateRecoveryYield {
			return nil // Resume this window on the next poll.
		}
		if err != nil && err != errCertificateWindowEnd {
			return err
		}
	}
	s.active, s.after = certificateWindow{}, certsync.SourceID{}
	return nil
}

// certificateReplay preserves progress across transient authorization changes.
// NotReady is not a failed write: old keys are still deleted, while withheld
// upserts are revisited on readiness. ACK failures use a separate bounded retry
// set and a slower repair sweep once they overflow or exhaust their budget.
type certificateReplay struct {
	scanned, scanThrough uint64
	scanAfter            certsync.SourceID
	failed               map[certsync.SourceID]certificateRetry
	held, repair         certificateSweep
	repairAt             time.Time
}

func (r *certificateReplay) reconcile(ctx context.Context, node string, plan certificateSourceScan,
	now func() time.Time, ready bool, deliver func(certsync.SourceID, bool) error, reportDegraded func()) error {
	attempt := func(id certsync.SourceID, repair bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := deliver(id, repair)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case err == nil:
			delete(r.failed, id)
		case errors.Is(err, errCertificateIneligible):
			return err // Keep the cursor and retry after authorization returns.
		case errors.Is(err, errCertificateNotReady):
			delete(r.failed, id) // The required tombstones were acknowledged.
			r.held.pending.include(id, plan.SourceRevision(id))
		default:
			retry, exists := r.failed[id]
			if (!exists && len(r.failed) >= maxCertificateRetriesPerSession) || retry.attempts+1 >= maxCertificateAttemptsPerSource {
				delete(r.failed, id)
				r.repair.pending.include(id, plan.SourceRevision(id))
				if r.repairAt.IsZero() {
					r.repairAt = now().Add(certificateRecoveryDelay)
					reportDegraded()
				}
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
		return nil
	}
	unlessPending := func(id certsync.SourceID, repair bool) error {
		if _, pending := r.failed[id]; pending {
			return nil // The bounded retry will read the latest plan.
		}
		return attempt(id, repair)
	}
	yielded := false
	if latest := plan.Revision(); latest > r.scanned {
		if r.scanThrough == 0 {
			r.scanThrough = latest
		}
		remaining := certificateScanBatch
		err := plan.VisitNodeSources(node, r.scanned, r.scanThrough, r.scanAfter, func(id certsync.SourceID) error {
			if remaining == 0 {
				return errCertificateScanYield
			}
			if err := unlessPending(id, false); err != nil {
				return err
			}
			remaining--
			r.scanAfter = id
			return nil
		})
		switch {
		case err == nil:
			r.scanned, r.scanThrough, r.scanAfter = r.scanThrough, 0, certsync.SourceID{}
		case errors.Is(err, errCertificateScanYield):
			yielded = true
		default:
			return err
		}
	}
	retried := 0
	for id, retry := range r.failed {
		if !retry.due.After(now()) {
			if err := attempt(id, false); err != nil {
				return err
			}
			retried++
			if retried >= maxCertificateRetriesPerPass {
				break
			}
		}
	}
	if ready {
		r.held.start()
		if err := r.held.run(node, plan, certificateReadyBatch, func(id certsync.SourceID) error {
			return unlessPending(id, false)
		}); err != nil {
			return err
		}
	}
	if r.repair.active.through == 0 && !r.repairAt.IsZero() && !r.repairAt.After(now()) {
		r.repair.start()
		r.repairAt = time.Time{}
	}
	if err := r.repair.run(node, plan, certificateRecoveryBatch, func(id certsync.SourceID) error {
		return unlessPending(id, true)
	}); err != nil {
		return err
	}
	if yielded {
		return errCertificateScanYield
	}
	return nil
}
