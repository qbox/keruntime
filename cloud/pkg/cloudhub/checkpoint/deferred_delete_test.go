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
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	kt "k8s.io/client-go/testing"
)

func TestDeferredDeleteNeverRefreshesStalePreconditions(t *testing.T) {
	key := Key{Namespace: "canary", Name: Name("edge-1", "source")}
	for _, tc := range []struct {
		name     string
		first    *apierrors.StatusError
		want     string
		attempts int
	}{
		{"transient", apierrors.NewTooManyRequests("retry", 0), "deferred_delete_succeeded", 2},
		{"changed", apierrors.NewConflict(schema.GroupResource{Resource: "objectsyncs"}, key.Name, context.Canceled), "deferred_delete_conflict", 1},
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "objectsyncs"}, key.Name, context.Canceled), "deferred_delete_failed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job := deferredDelete{key: key, uid: "old-uid", resourceVersion: "17", deadline: time.Now().Add(time.Minute)}
			var calls int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := atomic.AddInt32(&calls, 1)
				var options metav1.DeleteOptions
				if r.Method != http.MethodDelete || r.URL.Path != "/apis/reliablesyncs.kubeedge.io/v1alpha1/namespaces/canary/objectsyncs/"+key.Name {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				err := json.NewDecoder(r.Body).Decode(&options)
				p := options.Preconditions
				if err != nil || p == nil || p.UID == nil || p.ResourceVersion == nil || *p.UID != job.uid || *p.ResourceVersion != job.resourceVersion {
					t.Errorf("cleanup used different checkpoint preconditions: %+v (%v)", p, err)
				}
				w.Header().Set("Content-Type", "application/json")
				if attempt == 1 {
					status := tc.first.ErrStatus
					status.Kind, status.APIVersion = "Status", "v1"
					w.WriteHeader(int(status.Code))
					_ = json.NewEncoder(w).Encode(status)
					return
				}
				_, _ = fmt.Fprint(w, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
			}))
			t.Cleanup(srv.Close)
			s := New(context.Background(), dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL}), key.Namespace)
			result, err := s.cleanupDeferredDelete(job, rate.NewLimiter(rate.Inf, 1))
			if count := atomic.LoadInt32(&calls); result != tc.want || (err == nil) != (tc.attempts == 2) || count != int32(tc.attempts) {
				t.Fatalf("got %s (%v), calls %d", result, err, count)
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
	if s.DeferAcknowledgedDelete(key, Record{UID: rec.UID}) ||
		s.DeferAcknowledgedDelete(Key{Namespace: "other", Name: key.Name}, rec) ||
		s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: "legacy.record"}, rec) {
		t.Fatal("invalid, out-of-scope, or legacy checkpoint was queued")
	}
	cancel()
	if s.DeferAcknowledgedDelete(key, rec) {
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
	if !s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: Name("edge", "active")}, rec) {
		t.Fatal("first cleanup did not queue")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("deferred worker did not start")
	}
	for i := 0; i < deferredDeleteCapacity; i++ {
		if !s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: Name("edge", fmt.Sprint(i))}, rec) {
			t.Fatalf("cleanup %d did not queue", i)
		}
	}
	if s.DeferAcknowledgedDelete(Key{Namespace: "canary", Name: Name("edge", "overflow")}, rec) {
		t.Fatal("full cleanup queue accepted more work")
	}
}
