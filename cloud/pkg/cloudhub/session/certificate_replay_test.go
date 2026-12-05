package session

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
)

type testSource struct {
	name    string
	changed uint64
}
type replayTestPlan struct {
	rev     uint64
	sources []testSource
}

func (p replayTestPlan) Revision() uint64 { return p.rev }
func (p replayTestPlan) SourceRevision(id certsync.SourceID) uint64 {
	for _, source := range p.sources {
		if source.name == id.Name {
			return source.changed
		}
	}
	return 0
}

func (p replayTestPlan) VisitNodeSources(_ string, since, through uint64, after certsync.SourceID, visit func(certsync.SourceID) error) error {
	for _, source := range p.sources {
		if source.changed > since && source.changed <= through && source.name > after.Name {
			if err := visit(certsync.SourceID{Namespace: "certs", Name: source.name}); err != nil {
				return err
			}
		}
	}
	return nil
}

func TestCertificateReplayIsolatesFailureAndBacksOff(t *testing.T) {
	var replay certificateReplay
	now := time.Unix(100, 0)
	revision := replayTestPlan{1, []testSource{{"a", 1}, {"b", 1}, {"c", 1}}}
	var got []string
	check := func(plan replayTestPlan, advance time.Duration, broken bool, want []string) {
		t.Helper()
		now = now.Add(advance)
		got = nil
		err := replay.reconcile(context.Background(), "edge", plan, func() time.Time { return now }, true, func(id certsync.SourceID, repair bool) error {
			got = append(got, id.Name)
			if id.Name == "b" && broken {
				return ErrWaitTimeout
			}
			return nil
		}, func() { t.Error("unexpected background repair") })
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("delivery = %v, %v; want %v", got, err, want)
		}
	}
	check(revision, 0, true, []string{"a", "b", "c"})
	check(revision, time.Second, true, nil)
	check(revision, 4*time.Second, true, []string{"b"})
	check(revision, 5*time.Second, true, nil)
	check(replayTestPlan{2, []testSource{{"a", 1}, {"b", 2}, {"c", 2}}}, 0, true, []string{"c"})
	check(replayTestPlan{2, []testSource{{"a", 1}, {"b", 2}, {"c", 2}}}, 5*time.Second, false, []string{"b"})
	if replay.scanned != 2 || len(replay.failed) != 0 {
		t.Fatalf("unexpected replay state: %+v", replay)
	}
}

func TestCertificateReplayContinuesWhenFullAndRepairsOverflow(t *testing.T) {
	var replay certificateReplay
	now := time.Unix(100, 0)
	first := replayTestPlan{rev: 1}
	overflow := fmt.Sprintf("%03d", maxCertificateRetriesPerSession)
	for i := 0; i <= maxCertificateRetriesPerSession; i++ {
		first.sources = append(first.sources, testSource{fmt.Sprintf("%03d", i), 1})
	}
	first.sources = append(first.sources, testSource{"healthy", 1})
	wantDisruption := 0
	var got, repaired []string
	run := func(plan replayTestPlan, heal bool) {
		t.Helper()
		got = nil
		err := replay.reconcile(context.Background(), "edge", plan, func() time.Time { return now }, true, func(id certsync.SourceID, repair bool) error {
			got = append(got, id.Name)
			if repair {
				repaired = append(repaired, id.Name)
			}
			if !heal && id.Name < "healthy" {
				return ErrWaitTimeout
			}
			return nil
		}, func() { wantDisruption++ })
		if err != nil || len(replay.failed) > maxCertificateRetriesPerSession {
			t.Fatalf("error=%v unbounded failures=%d", err, len(replay.failed))
		}
	}
	run(first, false)
	if len(got) != len(first.sources) || got[len(got)-1] != "healthy" || replay.scanned != 1 || wantDisruption != 1 {
		t.Fatalf("overflow stalled normal scan: got=%v replay=%+v alerts=%d", got, replay, wantDisruption)
	}
	second := replayTestPlan{rev: 2, sources: append(append([]testSource{}, first.sources...), testSource{"new", 2})}
	run(second, false)
	if !reflect.DeepEqual(got, []string{"new"}) {
		t.Fatalf("new revision blocked by failed sources: %v", got)
	}
	now = now.Add(certificateRecoveryDelay)
	foundOverflow := false
	for i := 0; i <= len(second.sources)/certificateRecoveryBatch; i++ {
		run(second, true)
		if len(got) > certificateRecoveryBatch+maxCertificateRetriesPerPass {
			t.Fatalf("repair was not bounded: %v", got)
		}
		for _, name := range got {
			foundOverflow = foundOverflow || name == overflow
		}
	}
	if !foundOverflow || !reflect.DeepEqual(repaired, []string{overflow}) || replay.repair.active.through != 0 {
		t.Fatalf("overflow source was not retried: %+v", replay)
	}
}

func TestCertificateReplayMovesExhaustedSourceToRepair(t *testing.T) {
	var replay certificateReplay
	now := time.Unix(100, 0)
	plan := replayTestPlan{rev: 1, sources: []testSource{{"broken", 1}}}
	attempts, degraded := 0, 0
	for i := 0; i < maxCertificateAttemptsPerSource; i++ {
		if err := replay.reconcile(context.Background(), "edge", plan, func() time.Time { return now }, true, func(certsync.SourceID, bool) error {
			attempts++
			return ErrWaitTimeout
		}, func() { degraded++ }); err != nil {
			t.Fatal(err)
		}
		now = now.Add(certificateRetryMax)
	}
	if attempts != maxCertificateAttemptsPerSource || len(replay.failed) != 0 || degraded != 1 || replay.repairAt.IsZero() {
		t.Fatalf("retry attempt budget not enforced: attempts=%d alerts=%d replay=%+v", attempts, degraded, replay)
	}
}

func TestCertificateReplayPreservesProgressAcrossReadinessAndAuthorizationChanges(t *testing.T) {
	var replay certificateReplay
	plan := replayTestPlan{1, []testSource{{"a", 1}, {"b", 1}}}
	now := time.Now()
	var got []string
	blocked := map[string]error{}
	run := func(ready bool, wantErr error, want ...string) {
		t.Helper()
		got = nil
		err := replay.reconcile(context.Background(), "edge", plan, func() time.Time { return now }, ready, func(id certsync.SourceID, _ bool) error {
			got = append(got, id.Name)
			return blocked[id.Name]
		}, func() { t.Error("eligibility changes are not repair failures") })
		if err != wantErr || !reflect.DeepEqual(got, want) {
			t.Fatalf("delivery = %v, %v; want %v, %v", got, err, want, wantErr)
		}
	}
	blocked["b"] = errCertificateIneligible
	run(true, errCertificateIneligible, "a", "b")
	delete(blocked, "b")
	run(true, nil, "b")
	// While NotReady, a live update is held, but a later deletion still runs.
	plan = replayTestPlan{2, []testSource{{"a", 1}, {"b", 1}, {"live", 2}, {"revoked", 2}}}
	blocked["live"] = errCertificateNotReady
	run(false, nil, "live", "revoked")
	run(false, nil)
	delete(blocked, "live")
	run(true, nil, "live")
	run(false, nil)
	run(true, nil)
	if replay.scanned != 2 || len(replay.failed) != 0 {
		t.Fatalf("readiness transition lost replay progress: %+v", replay)
	}
}

func TestCertificatePrimaryScanYieldsAndResumes(t *testing.T) {
	p := replayTestPlan{rev: 1}
	for i := 0; i <= certificateScanBatch; i++ {
		p.sources = append(p.sources, testSource{fmt.Sprintf("%04d", i), 1})
	}
	var r certificateReplay
	var delivered []string
	step := func(want error) {
		t.Helper()
		err := r.reconcile(context.Background(), "edge", p, time.Now, true, func(id certsync.SourceID, _ bool) error {
			delivered = append(delivered, id.Name)
			return nil
		}, func() { t.Error("unexpected repair") })
		if !errors.Is(err, want) {
			t.Fatalf("scan result = %v; want %v", err, want)
		}
	}
	step(errCertificateScanYield)
	if len(delivered) != certificateScanBatch || r.scanned != 0 {
		t.Fatalf("did not yield after %d sources: got %d", certificateScanBatch, len(delivered))
	}
	step(nil)
	if len(delivered) != len(p.sources) || r.scanned != 1 || delivered[len(delivered)-1] != p.sources[len(p.sources)-1].name {
		t.Fatalf("did not finish at the next source: got %v", delivered)
	}
}
