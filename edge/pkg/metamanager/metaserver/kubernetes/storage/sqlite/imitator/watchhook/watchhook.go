package watchhook

import (
	"sync"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/pkg/metaserver"
)

type WatchHook struct {
	GVR             schema.GroupVersionResource
	Namespace       string
	Name            string
	ResourceVersion uint64
	id              string
	Receiver
	observedUIDs map[string]string
	stopped      bool
	lock         sync.Mutex
}

func NewWatchHook(key string, rev uint64, receiver Receiver) (*WatchHook, error) {
	id := uuid.New().String()
	gvr, ns, name := metaserver.ParseKey(key)
	wh := &WatchHook{
		id:              id,
		GVR:             gvr,
		Namespace:       ns,
		Name:            name,
		ResourceVersion: rev,
		Receiver:        receiver,
		observedUIDs:    make(map[string]string),
	}
	err := AddHook(wh)
	return wh, err
}

func (h *WatchHook) Do(event watch.Event) error {
	h.Lock()
	defer h.UnLock()
	if h.stopped {
		return nil
	}
	return h.Receive(event)
}

func (h *WatchHook) GetGVR() schema.GroupVersionResource {
	return h.GVR
}

func (h *WatchHook) GetNamespace() string {
	return h.Namespace
}

func (h *WatchHook) GetName() string {
	return h.Name
}
func (h *WatchHook) GetResourceVersion() uint64 {
	return h.ResourceVersion
}

// deliver keeps the UID decision, send, and observed state in the same
// critical section. An Added event for a replacement cannot race past the
// UID check and then be followed by the old pod's deletion.
func (h *WatchHook) deliver(key, uid string, event watch.Event, podDeletion bool) error {
	h.lock.Lock()
	defer h.lock.Unlock()
	if h.stopped {
		return nil
	}
	if observed := h.observedUIDs[key]; podDeletion && observed != "" && uid != "" && observed != uid {
		return nil
	}
	if err := h.Receive(event); err != nil {
		return err
	}
	switch event.Type {
	case watch.Added, watch.Modified:
		h.observedUIDs[key] = uid
	case watch.Deleted:
		delete(h.observedUIDs, key)
	}
	return nil
}

func (h *WatchHook) Stop() {
	h.Lock()
	defer h.UnLock()
	if h.stopped {
		return
	}
	h.stopped = true
	if err := DeleteHook(h.id); err != nil {
		klog.Error(err)
	}
}

func (h *WatchHook) Lock() {
	h.lock.Lock()
}

func (h *WatchHook) UnLock() {
	h.lock.Unlock()
}
