package watchhook

import (
	"fmt"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/apiserver/pkg/storage/etcd3"
	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/pkg/metaserver"
)

var (
	hooksLock sync.RWMutex
	// hooks is a map from hook.id to hook
	hooks = make(map[string]*WatchHook)
)

func AddHook(hook *WatchHook) error {
	hooksLock.Lock()
	defer hooksLock.Unlock()
	if _, exists := hooks[hook.id]; exists {
		return fmt.Errorf("unable to add hook %v because it was already registered", hook.id)
	}
	hooks[hook.id] = hook
	return nil
}

func DeleteHook(id string) error {
	hooksLock.Lock()
	defer hooksLock.Unlock()
	if _, exists := hooks[id]; exists {
		delete(hooks, id)
		return nil
	}
	return fmt.Errorf("unable to delete %q because it was not registered", id)
}

// Trigger trigger the corresponding hook to serve watch based on the event passed in
func Trigger(e watch.Event) {
	trigger(e, false)
}

// TriggerPodDeletion delivers a cloud deletion or invalidates matching watches
// when the local deletion has no cloud resource version.
func TriggerPodDeletion(e watch.Event) {
	trigger(e, true)
}

func trigger(e watch.Event, podDeletion bool) {
	key, err := metaserver.KeyFuncObj(e.Object)
	if err != nil {
		klog.Errorf("failed to get key, %v", err)
		return
	}
	gvr, ns, name := metaserver.ParseKey(key)
	accessor, accessorErr := meta.Accessor(e.Object)
	if accessorErr != nil {
		klog.Errorf("failed to get accessor, %v", accessorErr)
		return
	}
	localDeletion := podDeletion && e.Type == watch.Deleted && accessor.GetResourceVersion() == ""
	event := e
	if localDeletion {
		status := apierrors.NewResourceExpired("local Pod cache changed without a cloud resource version; relist").Status()
		event = watch.Event{Type: watch.Error, Object: &status}
	}
	hooksLock.RLock()
	hookList := make([]*WatchHook, 0, len(hooks))
	for _, hook := range hooks {
		hookList = append(hookList, hook)
	}
	hooksLock.RUnlock()
	for _, hook := range hookList {
		if (!hook.GetGVR().Empty() && hook.GetGVR() != gvr) ||
			(hook.GetNamespace() != "" && hook.GetNamespace() != ns) ||
			(hook.GetName() != "" && hook.GetName() != name) {
			continue
		}
		if !localDeletion && hook.GetResourceVersion() != 0 {
			rev, err := etcd3.Versioner.ParseResourceVersion(accessor.GetResourceVersion())
			if err != nil {
				klog.Errorf("failed to parse resource version, %v", err)
				return
			}
			if rev <= hook.GetResourceVersion() {
				continue
			}
		}
		if err := hook.deliver(key, string(accessor.GetUID()), event, podDeletion); err != nil {
			klog.Errorf("failed to operate event, %v", err)
		}
	}
}
