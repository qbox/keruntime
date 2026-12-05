package checkpoint

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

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
	t.Cleanup(func() {
		cancel()
		close(release)
	})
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
