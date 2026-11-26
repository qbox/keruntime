package sqlite

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/kubeedge/kubeedge/edge/pkg/metamanager/metaserver/kubernetes/storage/sqlite/imitator"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/storage"
)

func watchTestPod(uid types.UID) *unstructured.Unstructured {
	pod := &unstructured.Unstructured{}
	pod.SetAPIVersion("v1")
	pod.SetKind("Pod")
	pod.SetNamespace("default")
	pod.SetName("pod")
	pod.SetUID(uid)
	return pod
}

func receiveWatchTestEvent(t *testing.T, events <-chan watch.Event) watch.Event {
	t.Helper()
	select {
	case event, ok := <-events:
		if !ok {
			t.Fatal("watch closed before delivering an expected event")
		}
		return event
	case <-time.After(time.Second):
		t.Fatal("missing watch event")
		return watch.Event{}
	}
}

func TestWatchPreservesReplacementFromInitialSnapshot(t *testing.T) {
	wc := newWatcher(nil, nil).createWatchChan(context.Background(), "/core/v1/pods/default", 0, true, storage.Everything)
	defer wc.cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go wc.processEvent(&wg)

	wc.sendEvent(&watch.Event{Type: watch.Added, Object: watchTestPod("new")})
	wc.sendEvent(&watch.Event{Type: watch.Deleted, Object: watchTestPod("old")})
	wc.sendEvent(&watch.Event{Type: watch.Deleted, Object: watchTestPod("new")})
	add := receiveWatchTestEvent(t, wc.ResultChan())
	deleted := receiveWatchTestEvent(t, wc.ResultChan())
	if add.Type != watch.Added || deleted.Type != watch.Deleted || deleted.Object.(*unstructured.Unstructured).GetUID() != "new" {
		t.Fatalf("out-of-order deletion escaped to the watch client: add=%+v delete=%+v", add, deleted)
	}
}

type testWatchClient struct {
	imitator.Client
	events <-chan watch.Event
	rv     uint64
}

func (c *testWatchClient) Watch(_ context.Context, _ string, rv uint64) <-chan watch.Event {
	c.rv = rv
	return c.events
}

func TestWatchQueuesDistinctEventsFromExclusiveSnapshotRevision(t *testing.T) {
	ch := make(chan watch.Event, 2)
	ch <- watch.Event{Type: watch.Added, Object: watchTestPod("first")}
	ch <- watch.Event{Type: watch.Added, Object: watchTestPod("second")}
	close(ch)
	client := &testWatchClient{events: ch}
	wc := newWatcher(client, nil).createWatchChan(context.Background(), "/core/v1/pods/default", 200, true, storage.Everything)
	defer wc.cancel()
	wc.startWatching(make(chan struct{}))

	if client.rv != 200 {
		t.Fatalf("watch would skip the first revision after the snapshot: %d", client.rv)
	}
	for _, uid := range []types.UID{"first", "second"} {
		event := <-wc.incomingEventChan
		if got := event.Object.(*unstructured.Unstructured).GetUID(); got != uid {
			t.Fatalf("queued watch event aliased a later event: got %s, want %s", got, uid)
		}
	}
}

func TestWatchDeliversExpiredAndCloses(t *testing.T) {
	ch := make(chan watch.Event, 1)
	status := apierrors.NewResourceExpired("relist").Status()
	ch <- watch.Event{Type: watch.Error, Object: &status}
	client := &testWatchClient{events: ch}
	wc := newWatcher(client, nil).createWatchChan(context.Background(), "/core/v1/pods/default", 200, true, storage.Everything)
	defer close(ch)
	defer wc.cancel()
	go wc.run()

	event := receiveWatchTestEvent(t, wc.ResultChan())
	if event.Type != watch.Error || !apierrors.IsResourceExpired(apierrors.FromObject(event.Object)) {
		t.Fatalf("client cannot relist after event %+v", event)
	}
	select {
	case _, ok := <-wc.ResultChan():
		if ok {
			t.Fatal("watch continued after Expired")
		}
	case <-time.After(time.Second):
		t.Fatal("watch did not close after Expired")
	}
}
