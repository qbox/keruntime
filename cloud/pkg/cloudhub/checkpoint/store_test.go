package checkpoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"
	kt "k8s.io/client-go/testing"
)

func fakeRecord(rv string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "reliablesyncs.kubeedge.io/v1alpha1", "kind": "ObjectSync",
		"metadata": map[string]interface{}{"namespace": "default", "name": "node.uid", "uid": "checkpoint-a", "resourceVersion": "1"},
		"status":   map[string]interface{}{"objectResourceVersion": rv},
	}}
}
func testStore(t *testing.T, ob ...runtime.Object) (*Store, *fake.FakeDynamicClient) {
	t.Helper()
	d := fake.NewSimpleDynamicClient(runtime.NewScheme(), ob...)
	s := New(context.Background(), d)
	s.limit = rate.NewLimiter(rate.Inf, 1)
	return s, d
}

var testKey = Key{Namespace: "default", Name: "node.uid"}
var testRef = Reference{Key: testKey, APIVersion: "v1", Kind: "Pod", ObjectName: "streamd"}

func TestLookupDoesNotTreatAPIErrorAsMissing(t *testing.T) {
	s, d := testStore(t, fakeRecord("42"))
	count := 0
	d.PrependReactor("get", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		count++
		if count == 1 {
			return true, nil, apierrors.NewTooManyRequests("retry", 0)
		}
		return false, nil, nil
	})
	if _, e := s.Prepare(context.Background(), testRef); !apierrors.IsTooManyRequests(e) {
		t.Fatalf("first lookup = %v", e)
	}
	v, e := s.Prepare(context.Background(), testRef)
	if e != nil || v.Confirmed != "42" {
		t.Fatalf("retry => %+v %v", v, e)
	}
	v, e = s.Lookup(context.Background(), testKey)
	if e != nil || v.Confirmed != "42" || count != 2 {
		t.Fatalf("cached => %+v %v gets=%d", v, e, count)
	}
	for _, a := range d.Actions() {
		if a.GetVerb() != "get" {
			t.Fatalf("unexpected verb %s", a.GetVerb())
		}
	}
}

func TestCreateInitializesCheckpointAndACKNeverRegresses(t *testing.T) {
	s, d := testStore(t)
	d.PrependReactor("create", "objectsyncs", func(a kt.Action) (bool, runtime.Object, error) {
		o := a.(kt.CreateAction).GetObject().(*unstructured.Unstructured)
		o.SetUID("checkpoint-created")
		o.SetResourceVersion("11")
		return false, nil, nil
	})
	v, e := s.Prepare(context.Background(), testRef)
	if e != nil || v.UID != "checkpoint-created" || v.Confirmed != "0" {
		t.Fatalf("prepared %+v %v", v, e)
	}
	if e = s.Acknowledge(context.Background(), testKey, v.UID, "45"); e != nil {
		t.Fatal(e)
	}
	if e = s.Acknowledge(context.Background(), testKey, v.UID, "44"); e != nil {
		t.Fatal(e)
	}
	if e = s.Acknowledge(context.Background(), testKey, "superseded-incarnation", "51"); e != nil {
		t.Fatal(e)
	}
	v, e = s.Lookup(context.Background(), testKey)
	if e != nil || v.Confirmed != "45" {
		t.Fatalf("final confirmed %+v %v", v, e)
	}
	for _, a := range d.Actions() {
		if a.GetVerb() == "list" || a.GetVerb() == "watch" {
			t.Fatalf("collection request %v", a)
		}
	}
}

func TestDeleteTreatsAbsentAsDoneAndFencesReplacement(t *testing.T) {
	s, d := testStore(t, fakeRecord("42"))
	old := Record{UID: "checkpoint-a", ResourceVersion: "1", Confirmed: "42"}
	gvr := schema.GroupVersionResource{Group: "reliablesyncs.kubeedge.io", Version: "v1alpha1", Resource: "objectsyncs"}
	replaced := fakeRecord("43")
	replaced.SetUID("checkpoint-b")
	replaced.SetResourceVersion("2")
	if e := d.Tracker().Update(gvr, replaced, "default"); e != nil {
		t.Fatal(e)
	}
	tries := 0
	d.PrependReactor("delete", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		tries++
		return true, nil, apierrors.NewConflict(gvr.GroupResource(), testKey.Name, fmt.Errorf("replacement"))
	})
	if e := s.Remove(context.Background(), testKey, old); e != nil {
		t.Fatal(e)
	}
	if tries != 1 {
		t.Fatalf("delete attempts %d", tries)
	}
	if e := s.Acknowledge(context.Background(), testKey, types.UID("checkpoint-a"), "44"); e != nil {
		t.Fatal(e)
	}
	v, e := s.Lookup(context.Background(), testKey)
	if e != nil || v.UID != "checkpoint-b" || v.Confirmed != "43" {
		t.Fatalf("replacement %+v %v", v, e)
	}
	if e = d.Tracker().Delete(gvr, "default", testKey.Name); e != nil {
		t.Fatal(e)
	}
	if e = s.Acknowledge(context.Background(), testKey, "checkpoint-b", "99"); e != nil {
		t.Fatal(e)
	}
	for _, a := range d.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("old ACK recreated checkpoint")
		}
	}
	d.PrependReactor("delete", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(gvr.GroupResource(), testKey.Name)
	})
	if e = s.Remove(context.Background(), testKey, old); e != nil {
		t.Fatalf("404 is terminal: %v", e)
	}
}

func TestDeleteSendsUIDAndResourceVersion(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		var opt metav1.DeleteOptions
		err := json.NewDecoder(r.Body).Decode(&opt)
		if r.Method != http.MethodDelete || err != nil || opt.Preconditions == nil ||
			opt.Preconditions.UID == nil || *opt.Preconditions.UID != "checkpoint-a" ||
			opt.Preconditions.ResourceVersion == nil || *opt.Preconditions.ResourceVersion != "1" {
			t.Errorf("missing expected DELETE preconditions: %v %v", opt.Preconditions, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"apiVersion":"v1","kind":"Status","status":"Failure","reason":"NotFound","code":404}`)
	}))
	defer srv.Close()
	client := dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL})
	s := New(context.Background(), client)
	if err := s.Remove(context.Background(), testKey, Record{UID: "checkpoint-a", ResourceVersion: "1"}); err != nil {
		t.Fatal(err)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("delete attempts: %d", n)
	}
}

func TestSharedLookupAndGlobalConcurrency(t *testing.T) {
	var in, max, calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&in, 1)
		defer atomic.AddInt32(&in, -1)
		for {
			p := atomic.LoadInt32(&max)
			if p >= n || atomic.CompareAndSwapInt32(&max, p, n) {
				break
			}
		}
		atomic.AddInt32(&calls, 1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"apiVersion":"reliablesyncs.kubeedge.io/v1alpha1","kind":"ObjectSync","metadata":{"uid":"cp","resourceVersion":"1"},"status":{"objectResourceVersion":"1"}}`)
	}))
	defer srv.Close()
	client := dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL, QPS: 2000, Burst: 100})
	s := New(context.Background(), client)
	s.limit = rate.NewLimiter(rate.Inf, 1)
	var wg sync.WaitGroup
	batch := func(unique bool) {
		for i := 0; i < 23; i++ {
			k := testKey
			if unique {
				k.Name = fmt.Sprintf("other-%d", i)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, e := s.Lookup(context.Background(), k)
				if e != nil {
					t.Error(e)
				}
			}()
		}
		wg.Wait()
	}
	batch(false)
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("coalesced calls %d", n)
	}
	batch(true)
	if got := atomic.LoadInt32(&max); got < 2 || got > maxInflight {
		t.Fatalf("max concurrent calls %d", got)
	}
}

func TestReadDeadlineIsNotCachedAsAbsence(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"apiVersion":"reliablesyncs.kubeedge.io/v1alpha1","kind":"ObjectSync","metadata":{"uid":"cp","resourceVersion":"1"},"status":{"objectResourceVersion":"42"}}`)
	}))
	defer srv.Close()
	client := dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL})
	s := New(context.Background(), client)
	if _, err := s.Lookup(context.Background(), testKey); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first read: %v", err)
	}
	v, err := s.Lookup(context.Background(), testKey)
	if err != nil || v.Confirmed != "42" {
		t.Fatalf("retry: %+v %v", v, err)
	}
}
