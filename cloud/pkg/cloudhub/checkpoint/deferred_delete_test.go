package checkpoint

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	kt "k8s.io/client-go/testing"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

func TestDeferredDeleteRefreshesOnlyWithinDeleteFence(t *testing.T) {
	key := Key{Namespace: "canary", Name: Name("edge-1", "source")}
	conflicted := apierrors.NewConflict(schema.GroupResource{Resource: "objectsyncs"}, key.Name, context.Canceled)
	for _, tc := range []struct {
		name          string
		first         *apierrors.StatusError
		currentUID    string
		confirmed     string
		deleteVersion uint64
		want          string
		gets, deletes int32
	}{
		{"transient", apierrors.NewTooManyRequests("retry", 0), "", "", 20, "deferred_delete_succeeded", 0, 2},
		{"late-ack", conflicted, "old-uid", "19", 20, "deferred_delete_succeeded", 1, 2},
		{"beyond-delete", conflicted, "old-uid", "21", 20, "deferred_delete_conflict", 1, 1},
		{"unversioned-metadata-change", conflicted, "old-uid", "15", 0, "deferred_delete_succeeded", 1, 2},
		{"unversioned-new-ack", conflicted, "old-uid", "16", 0, "deferred_delete_conflict", 1, 1},
		{"replacement", conflicted, "new-uid", "19", 20, "deferred_delete_superseded", 1, 1},
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "objectsyncs"}, key.Name, context.Canceled), "", "", 20, "deferred_delete_failed", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := deferredDelete{
				key: key, uid: "old-uid", resourceVersion: "17", confirmed: "15",
				deleteVersion: tc.deleteVersion, deadline: time.Now().Add(time.Minute),
			}
			var gets, deletes int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/apis/reliablesyncs.kubeedge.io/v1alpha1/namespaces/canary/objectsyncs/"+key.Name {
					t.Errorf("unexpected path: %s", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				switch r.Method {
				case http.MethodGet:
					atomic.AddInt32(&gets, 1)
					obj := fakeRecord(tc.confirmed)
					obj.SetUID(types.UID(tc.currentUID))
					obj.SetName(key.Name)
					obj.SetNamespace(key.Namespace)
					obj.SetResourceVersion("18")
					_ = json.NewEncoder(w).Encode(obj)
				case http.MethodDelete:
					attempt := atomic.AddInt32(&deletes, 1)
					wantRV := job.resourceVersion
					if attempt == 2 && tc.gets != 0 {
						wantRV = "18"
					}
					var options metav1.DeleteOptions
					err := json.NewDecoder(r.Body).Decode(&options)
					p := options.Preconditions
					if err != nil || p == nil || p.UID == nil || p.ResourceVersion == nil || *p.UID != job.uid || *p.ResourceVersion != wantRV {
						t.Errorf("cleanup used wrong checkpoint preconditions: %+v (%v)", p, err)
					}
					if attempt == 1 {
						status := tc.first.ErrStatus
						status.Kind, status.APIVersion = "Status", "v1"
						w.WriteHeader(int(status.Code))
						_ = json.NewEncoder(w).Encode(status)
						return
					}
					_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
				default:
					t.Errorf("unexpected method: %s", r.Method)
					w.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(srv.Close)
			s := New(context.Background(), dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL}), key.Namespace)
			result, err := s.cleanupDeferredDelete(job, rate.NewLimiter(rate.Inf, 1))
			wantError := tc.want == "deferred_delete_conflict" || tc.want == "deferred_delete_failed"
			if result != tc.want || (err != nil) != wantError {
				t.Fatalf("got %s (%v), want %s", result, err, tc.want)
			}
			if g, d := atomic.LoadInt32(&gets), atomic.LoadInt32(&deletes); g != tc.gets || d != tc.deletes {
				t.Fatalf("GET/DELETE = %d/%d, want %d/%d", g, d, tc.gets, tc.deletes)
			}
		})
	}
}

func TestDeferredDeleteRejectsInvalidOrStoppedWork(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	s := New(ctx, fake.NewSimpleDynamicClient(runtime.NewScheme()), "canary")
	key := Key{Namespace: "canary", Name: Name("edge", "source")}
	rec := Record{UID: "cp", ResourceVersion: "1"}
	t.Cleanup(cancel)
	if s.DeferAcknowledgedDelete(key, Record{UID: rec.UID}, "") ||
		s.DeferAcknowledgedDelete(Key{Namespace: "other", Name: key.Name}, rec, "") ||
		s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: "legacy.record"}, rec, "") {
		t.Fatal("invalid, out-of-scope, or legacy checkpoint was queued")
	}
	cancel()
	if s.DeferAcknowledgedDelete(key, rec, "") {
		t.Fatal("checkpoint accepted after replica shutdown")
	}
}

func TestDeferredDeleteQueueIsBounded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started, release := make(chan struct{}), make(chan struct{})
	var called bool
	d := fake.NewSimpleDynamicClient(runtime.NewScheme())
	d.PrependReactor("delete", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		if !called {
			called = true
			close(started)
		}
		<-release
		return true, nil, nil
	})
	s := New(ctx, d, "canary")
	done := make(chan struct{})
	s.deferredDeletes.start.Do(func() {})
	go func() { defer close(done); s.runDeferredDeletes() }()
	t.Cleanup(func() {
		cancel()
		close(release)
		<-done
	})
	rec := Record{UID: "cp", ResourceVersion: "1"}
	if !s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: Name("edge", "active")}, rec, "") {
		t.Fatal("first cleanup did not queue")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred worker did not start")
	}
	for i := 0; i < deferredDeleteCapacity; i++ {
		if !s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: Name("edge", fmt.Sprint(i))}, rec, "") {
			t.Fatalf("cleanup %d did not queue", i)
		}
	}
	if s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: Name("edge", "overflow")}, rec, "") {
		t.Fatal("full cleanup queue accepted more work")
	}
}

func TestDeferredDeleteBurstHasAPILatencyHeadroom(t *testing.T) {
	// Include the in-flight job and charge a point GET as well as both
	// DELETEs for every job. Allow at least half the deadline for real API
	// latency, shared-budget contention and scheduling.
	requests := (deferredDeleteCapacity + 1) * (deferredDeleteAttempts + 1)
	tokenTime := time.Duration(requests) * time.Second / deferredDeleteRate
	if tokenTime > deferredDeleteMaxAge/2 {
		t.Fatalf("full conflicted queue needs %s of tokens alone, deadline %s", tokenTime, deferredDeleteMaxAge)
	}
}

// Exercise admission, the real rate-limited worker, HTTP conflict handling, and
// metric accounting together. Channels hold the first request until all 128
// waiting slots are occupied; no scheduling sleeps are used to create pressure.
func TestDeferredDeleteSaturatedQueueConflictOutcomes(t *testing.T) {
	metricValue := func(m prometheus.Metric) float64 {
		t.Helper()
		var value dto.Metric
		if err := m.Write(&value); err != nil {
			t.Fatal(err)
		}
		if value.Counter != nil {
			return value.Counter.GetValue()
		}
		return value.Gauge.GetValue()
	}
	outcomes := []string{"succeeded", "conflict", "superseded", "failed"}
	want := map[string]float64{"queued": 129, "queue_full": 1, "deadline": 0, "dropped": 0}
	before := map[string]float64{}
	for i := 0; i < 129; i++ {
		want[outcomes[i%len(outcomes)]]++
	}
	for label := range want {
		before[label] = metricValue(monitor.ObjectSyncDeliveryEvents.WithLabelValues("deferred_delete_" + label))
	}
	backlogBefore := metricValue(monitor.ObjectSyncDeferredDeleteBacklog)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	keys := make([]Key, 129)
	kinds := map[string]int{}
	for i := range keys {
		keys[i] = Key{Namespace: "canary", Name: Name("edge", fmt.Sprint(i))}
		kinds[keys[i].Name] = i % len(outcomes)
	}
	var mu sync.Mutex
	gets, deletes := map[string]int{}, map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/apis/reliablesyncs.kubeedge.io/v1alpha1/namespaces/canary/objectsyncs/")
		kind, ok := kinds[name]
		if !ok {
			t.Errorf("unexpected checkpoint path: %s", r.URL.Path)
			w.WriteHeader(500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			mu.Lock()
			gets[name]++
			mu.Unlock()
			obj := fakeRecord("19")
			obj.SetName(name)
			obj.SetNamespace("canary")
			obj.SetUID("old-uid")
			obj.SetResourceVersion("18")
			if kind == 2 {
				obj.SetUID("replacement-uid")
			}
			_ = json.NewEncoder(w).Encode(obj)
		case http.MethodDelete:
			mu.Lock()
			deletes[name]++
			attempt := deletes[name]
			mu.Unlock()
			if name == keys[0].Name && attempt == 1 {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
					return
				}
			}
			var opts metav1.DeleteOptions
			err := json.NewDecoder(r.Body).Decode(&opts)
			rv := "17"
			if attempt == 2 {
				rv = "18"
			}
			p := opts.Preconditions
			if err != nil || p == nil || p.UID == nil || p.ResourceVersion == nil || *p.UID != "old-uid" || *p.ResourceVersion != rv {
				t.Errorf("%s attempt %d: invalid preconditions %+v (%v)", name, attempt, p, err)
			}
			if kind == 0 && attempt == 2 {
				_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
				return
			}
			status := apierrors.NewConflict(schema.GroupResource{Resource: "objectsyncs"}, name, fmt.Errorf("injected conflict")).ErrStatus
			if kind == 3 {
				status = apierrors.NewForbidden(schema.GroupResource{Resource: "objectsyncs"}, name, fmt.Errorf("injected denial")).ErrStatus
			}
			status.Kind, status.APIVersion = "Status", "v1"
			w.WriteHeader(int(status.Code))
			_ = json.NewEncoder(w).Encode(status)
		default:
			t.Errorf("unexpected method: %s", r.Method)
			w.WriteHeader(405)
		}
	}))
	defer srv.Close()
	s := New(ctx, dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL}), "canary")
	// Own the worker's lifetime so all metric assertions run after it has exited.
	s.deferredDeletes.start.Do(func() {})
	go func() { defer close(done); s.runDeferredDeletes() }()
	defer func() { cancel(); unblock(); <-done }()
	rec := Record{UID: "old-uid", ResourceVersion: "17", Confirmed: "15"}
	if !s.DeferAcknowledgedDelete(keys[0], rec, "20") {
		t.Fatal("active job rejected")
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("worker did not start")
	}
	for _, key := range keys[1:] {
		if !s.DeferAcknowledgedDelete(key, rec, "20") {
			t.Fatal("waiting job rejected")
		}
	}
	if s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: Name("edge", "overflow")}, rec, "20") {
		t.Fatal("overflow accepted")
	}
	if got := metricValue(monitor.ObjectSyncDeferredDeleteBacklog) - backlogBefore; got != 129 {
		t.Fatalf("saturated backlog = %v, want 129", got)
	}
	unblock()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for metricValue(monitor.ObjectSyncDeferredDeleteBacklog) != backlogBefore {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("queue did not drain before deadline")
		}
	}
	cancel()
	<-done
	for label, expected := range want {
		if got := metricValue(monitor.ObjectSyncDeliveryEvents.WithLabelValues("deferred_delete_"+label)) - before[label]; got != expected {
			t.Errorf("%s delta = %v, want %v", label, got, expected)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for name, kind := range kinds {
		wantGets, wantDeletes := 1, 2
		if kind == 2 {
			wantDeletes = 1
		}
		if kind == 3 {
			wantGets, wantDeletes = 0, 1
		}
		if gets[name] != wantGets || deletes[name] != wantDeletes {
			t.Errorf("%s (%s): GET/DELETE = %d/%d, want %d/%d", name, outcomes[kind], gets[name], deletes[name], wantGets, wantDeletes)
		}
	}
}
