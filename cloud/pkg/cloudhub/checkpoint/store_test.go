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
		status := apierrors.NewNotFound(schema.GroupResource{Group: "reliablesyncs.kubeedge.io", Resource: "objectsyncs"}, testKey.Name).ErrStatus
		status.APIVersion, status.Kind = "v1", "Status"
		_ = json.NewEncoder(w).Encode(status)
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

func TestPrepareFirstSendUsesCreateAndStatusResponses(t *testing.T) {
	s, d := testStore(t)
	d.PrependReactor("create", "objectsyncs", func(a kt.Action) (bool, runtime.Object, error) {
		o := a.(kt.CreateAction).GetObject().(*unstructured.Unstructured)
		o.SetUID("checkpoint-created")
		o.SetResourceVersion("11")
		return false, nil, nil
	})
	calls := 0
	d.PrependReactor("update", "objectsyncs", func(a kt.Action) (bool, runtime.Object, error) {
		calls++
		o := a.(kt.UpdateAction).GetObject().(*unstructured.Unstructured)
		if a.GetSubresource() != "status" || o.GetUID() != "checkpoint-created" || o.GetResourceVersion() != "11" {
			t.Fatalf("initial status update was not fenced: %v", a)
		}
		return false, nil, nil
	})
	v, err := s.Prepare(context.Background(), testRef)
	if err != nil || v.Confirmed != "0" || calls != 1 {
		t.Fatalf("prepared %+v after %d updates: %v", v, calls, err)
	}
	actions := d.Actions()
	if len(actions) != 3 || actions[0].GetVerb() != "get" || actions[1].GetVerb() != "create" ||
		actions[2].GetVerb() != "update" {
		t.Fatalf("want GET / CREATE / UpdateStatus, got %v", actions)
	}
}

func TestPrepareRepairsFailedInitialStatus(t *testing.T) {
	initial := fakeRecord("")
	delete(initial.Object, "status")
	s, d := testStore(t, initial)
	updates := 0
	d.PrependReactor("update", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		updates++
		if updates == 1 {
			return true, nil, apierrors.NewTooManyRequests("retry", 0)
		}
		return false, nil, nil
	})
	if _, err := s.Prepare(context.Background(), testRef); !apierrors.IsTooManyRequests(err) {
		t.Fatalf("first prepare should not accept an uninitialized checkpoint: %v", err)
	}
	if v, err := s.Prepare(context.Background(), testRef); err != nil || v.UID != initial.GetUID() || v.Confirmed != "0" {
		t.Fatalf("second prepare got %+v: %v", v, err)
	}
	for _, a := range d.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("attempted to re-create pending record")
		}
	}
}

func TestCollection404DoesNotCreateOrFinishCleanup(t *testing.T) {
	s, d := testStore(t)
	d.PrependReactor("*", "objectsyncs", func(kt.Action) (bool, runtime.Object, error) {
		return true, nil, &apierrors.StatusError{ErrStatus: metav1.Status{Code: 404, Reason: metav1.StatusReasonNotFound}}
	})
	if _, err := s.Prepare(context.Background(), testRef); !Permanent(err) {
		t.Fatalf("collection 404 = %v", err)
	}
	if err := s.Acknowledge(context.Background(), testKey, "cp", "42"); !Permanent(err) {
		t.Fatalf("collection 404 disappeared on ACK: %v", err)
	}
	if err := s.Remove(context.Background(), testKey, Record{UID: "cp", ResourceVersion: "1"}); !Permanent(err) {
		t.Fatalf("collection 404 disappeared on deletion: %v", err)
	}
	for _, a := range d.Actions() {
		if a.GetVerb() == "create" {
			t.Fatal("collection 404 caused create")
		}
	}
}

func TestInvalidResourceVersionsDoNotPanicOrMutate(t *testing.T) {
	s, d := testStore(t, fakeRecord("bad-stored-version"))
	if err := s.Acknowledge(context.Background(), testKey, "cp", "bad-message-version"); !Permanent(err) {
		t.Fatalf("bad message version: %v", err)
	}
	if len(d.Actions()) != 0 {
		t.Fatal("bad message version touched API")
	}
	if err := s.Acknowledge(context.Background(), testKey, "checkpoint-a", "42"); !Permanent(err) {
		t.Fatalf("bad stored version: %v", err)
	}
	if len(d.Actions()) != 1 {
		t.Fatal("bad stored version attempted mutation")
	}
}

func TestReadAdmissionAndHTTPHaveSeparateBudgets(t *testing.T) {
	s, _ := testStore(t)
	s.gate = make(chan struct{}, 1)
	s.request = 50 * time.Millisecond
	s.admission = 3 * time.Second
	s.gate <- struct{}{}
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		close(started)
		result <- s.api(context.Background(), "get", func(ctx context.Context) error {
			if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) < 15*time.Millisecond {
				return fmt.Errorf("HTTP deadline already spent in queue")
			}
			return ctx.Err()
		})
	}()
	<-started
	time.Sleep(85 * time.Millisecond)
	<-s.gate
	if err := <-result; err != nil {
		t.Fatal(err)
	}

	s.admission = 20 * time.Millisecond
	s.gate <- struct{}{}
	defer func() { <-s.gate }()
	err := s.api(context.Background(), "get", func(context.Context) error {
		t.Fatal("saturated admission sent HTTP")
		return nil
	})
	if !errors.Is(err, errAdmission) {
		t.Fatalf("admission = %v", err)
	}
}

func TestLookupInvalidationIsPerKeyAndDoesNotReturnStaleSnapshot(t *testing.T) {
	for _, sameKey := range []bool{false, true} {
		t.Run(fmt.Sprint(sameKey), func(t *testing.T) {
			var calls int32
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := atomic.AddInt32(&calls, 1)
				if n == 1 {
					close(started)
					<-release
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, "{\"apiVersion\":\"reliablesyncs.kubeedge.io/v1alpha1\",\"kind\":\"ObjectSync\",\"metadata\":{\"uid\":\"cp\",\"resourceVersion\":\"%d\"},\"status\":{\"objectResourceVersion\":\"%d\"}}", n, n)
			}))
			defer srv.Close()
			defer unblock()
			s := New(context.Background(), dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL}))
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			result := make(chan error, 1)
			var expect string
			invalidate := Key{Namespace: "default", Name: "other.uid"}
			expect = "1"
			if sameKey {
				invalidate, expect = testKey, "2"
			}
			go func() {
				v, err := s.Lookup(ctx, testKey)
				if err == nil && v.Confirmed != expect {
					err = fmt.Errorf("got confirmed version %q, want %q", v.Confirmed, expect)
				}
				result <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			s.invalidate(invalidate)
			unblock()
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			v, err := s.Lookup(ctx, testKey)
			if err != nil || v.Confirmed != expect || fmt.Sprint(atomic.LoadInt32(&calls)) != expect {
				t.Fatalf("expected cached %s, got %+v error %v requests %d", expect, v, err, calls)
			}
		})
	}
}

func TestOnDemandCheckpointNamesSeparateCollidingLegacyTuples(t *testing.T) {
	if Name("edge", "zone1.example.u") == Name("edge.zone1.example", "u") {
		t.Fatal("ambiguous checkpoint identity")
	}
}

func TestScopedStoreRejectsBeforeCallingAPI(t *testing.T) {
	s, d := testStore(t)
	s.namespace = "canary"
	k := Key{Namespace: "default", Name: "other-checkpoint"}
	if _, err := s.Lookup(context.Background(), k); !Permanent(err) {
		t.Fatalf("out-of-scope lookup: %v", err)
	}
	if err := s.Remove(context.Background(), k, Record{UID: "uid"}); !Permanent(err) {
		t.Fatalf("out-of-scope remove: %v", err)
	}
	if err := s.Acknowledge(context.Background(), k, "uid", "7"); !Permanent(err) {
		t.Fatalf("out-of-scope ACK: %v", err)
	}
	if len(d.Actions()) != 0 {
		t.Fatal("out-of-scope checkpoint reached API")
	}
}

func TestPreparedACKUsesCASWithoutAnotherGET(t *testing.T) {
	s, d := testStore(t, fakeRecord("42"))
	record, err := s.Prepare(context.Background(), testRef)
	if err != nil {
		t.Fatal(err)
	}
	d.ClearActions()
	if err := s.AcknowledgePrepared(context.Background(), testKey, record, "43"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Lookup(context.Background(), testKey)
	actions := d.Actions()
	if err != nil || got.Confirmed != "43" || len(actions) != 1 || actions[0].GetVerb() != "update" || actions[0].GetSubresource() != "status" {
		t.Fatalf("prepared ACK should update status via CAS and reuse its result; got %v, %v, %v", got.Confirmed, actions, err)
	}
}

func TestDeleteRetriesConflictForSameIncarnation(t *testing.T) {
	var deletes int32
	gr := schema.GroupResource{Group: "reliablesyncs.kubeedge.io", Resource: "objectsyncs"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			current := fakeRecord("44")
			current.SetResourceVersion("2")
			_ = json.NewEncoder(w).Encode(current)
		case http.MethodDelete:
			var opt metav1.DeleteOptions
			n := atomic.AddInt32(&deletes, 1)
			if err := json.NewDecoder(r.Body).Decode(&opt); err != nil || opt.Preconditions == nil ||
				opt.Preconditions.UID == nil || *opt.Preconditions.UID != "checkpoint-a" ||
				opt.Preconditions.ResourceVersion == nil || *opt.Preconditions.ResourceVersion != fmt.Sprint(n) {
				t.Errorf("DELETE %d had invalid preconditions: %+v, %v", n, opt.Preconditions, err)
			}
			if n == 1 {
				status := apierrors.NewConflict(gr, testKey.Name, fmt.Errorf("status advanced")).ErrStatus
				status.APIVersion, status.Kind = "v1", "Status"
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(status)
			} else {
				_ = json.NewEncoder(w).Encode(metav1.Status{Status: metav1.StatusSuccess})
			}
		default:
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()
	s := New(context.Background(), dynamic.NewForConfigOrDie(&rest.Config{Host: srv.URL}))
	if err := s.Remove(context.Background(), testKey, Record{UID: "checkpoint-a", ResourceVersion: "1", Confirmed: "43"}); err != nil || atomic.LoadInt32(&deletes) != 2 {
		t.Fatalf("conditional cleanup should retry once: deletes=%d, err=%v", atomic.LoadInt32(&deletes), err)
	}
}

func TestExtraWorkloadCheckpointIsolation(t *testing.T) {
	ctx := context.Background()
	probe := fakeRecord("23")
	probe.SetNamespace("e2e-probe")
	probe.SetUID("probe-checkpoint")
	d := fake.NewSimpleDynamicClient(runtime.NewScheme(), fakeRecord("12"), probe)
	s := New(ctx, d, "default", "e2e-probe")
	ref := testRef
	ref.Key.Namespace = "e2e-probe"
	ref.ObjectName = "prober"
	r, err := s.Prepare(ctx, ref)
	if err != nil || r.Confirmed != "23" {
		t.Fatalf("probe: %+v, %v", r, err)
	}
	if err = s.Acknowledge(ctx, ref.Key, r.UID, "24"); err != nil {
		t.Fatal(err)
	}
	for ns, rv := range map[string]string{"default": "12", "e2e-probe": "24"} {
		r, err = s.Lookup(ctx, Key{Namespace: ns, Name: testKey.Name})
		if err != nil || r.Confirmed != rv {
			t.Fatalf("%s: %+v %v", ns, r, err)
		}
	}
	count := len(d.Actions())
	ref.Key.Namespace = "unrelated"
	if _, err = s.Prepare(ctx, ref); err == nil || len(d.Actions()) != count {
		t.Fatal("out-of-scope prepare must fail before contacting the API")
	}
}
