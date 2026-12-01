package session

import (
	"context"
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
func (p replayTestPlan) VisitSources(since, through uint64, after certsync.SourceID, visit func(certsync.SourceID) error) error {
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
		err := replay.reconcile(context.Background(), plan, func() time.Time { return now }, func(id certsync.SourceID) error {
			got = append(got, id.Name)
			if id.Name == "b" && broken {
				return ErrWaitTimeout
			}
			return nil
		})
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

func TestCertificateReplayBoundsFailuresAndResumesAcrossSnapshots(t *testing.T) {
	var replay certificateReplay
	now := time.Unix(100, 0)
	first := replayTestPlan{rev: 1}
	for i := 0; i < maxCertificateRetriesPerSession+2; i++ {
		first.sources = append(first.sources, testSource{fmt.Sprintf("%03d", i), 1})
	}
	var got []string
	if err := replay.reconcile(context.Background(), first, func() time.Time { return now }, func(id certsync.SourceID) error {
		got = append(got, id.Name)
		return ErrWaitTimeout
	}); err != nil || len(got) != maxCertificateRetriesPerSession || len(replay.failed) != maxCertificateRetriesPerSession {
		t.Fatalf("unbounded or aborted scan: got=%v replay=%+v err=%v", got, replay, err)
	}

	// A newly discovered source sorts before the first pass's cursor. It is
	// still picked up at its new revision, after completing the partial scan.
	second := replayTestPlan{rev: 2, sources: append([]testSource{{"-new", 2}}, first.sources...)}
	now = now.Add(certificateRetryBase)
	got = nil
	deliver := func(id certsync.SourceID) error { got = append(got, id.Name); return nil }
	if err := replay.reconcile(context.Background(), second, func() time.Time { return now }, deliver); err != nil {
		t.Fatal(err)
	}
	if replay.scanned != 1 || len(replay.failed) != 0 || len(got) != len(first.sources) {
		t.Fatalf("partial replay did not resume: got=%v replay=%+v", got, replay)
	}
	got = nil
	if err := replay.reconcile(context.Background(), second, func() time.Time { return now }, deliver); err != nil || !reflect.DeepEqual(got, []string{"-new"}) {
		t.Fatalf("new revision delivery = %v, %v", got, err)
	}
}
