// Package certsync reconciles native certificate Secrets for CloudCore edge
// sessions. It persists route history, not certificate data or node progress.
package certsync

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	corev1informer "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/kubernetes"
	corev1lister "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

const (
	refreshInterval = 15 * time.Second
	eventDebounce   = 200 * time.Millisecond
)

// Managed reports whether a Secret belongs to certificate sync. Scope is not
// part of ownership: an absent nodeName broadcasts, an explicit empty nodeName
// targets no node, and a non-empty nodeName targets only that node.
func Managed(secret *corev1.Secret) bool {
	return secret != nil && secret.Labels[constants.ConfigType] == constants.Native &&
		secret.Labels[constants.AppName] != "" && secret.Labels[constants.Domain] != ""
}

// Controller publishes immutable certificate delivery plans. The supplied
// informer must watch Secrets in all namespaces and be started by the caller.
// The controller only stores its durable catalog in the configured namespace.
type Controller struct {
	namespace string
	client    kubernetes.Interface
	informer  cache.SharedIndexInformer
	lister    corev1lister.SecretLister
	dirty     chan struct{}

	mu       sync.RWMutex
	snapshot *Snapshot
}

// New constructs a certificate sync controller. It does not start the informer
// or access the API server.
func New(namespace string, client kubernetes.Interface, secretInformer corev1informer.SecretInformer) *Controller {
	c := &Controller{
		namespace: namespace,
		client:    client,
		informer:  secretInformer.Informer(),
		lister:    secretInformer.Lister(),
		dirty:     make(chan struct{}, 1),
	}
	managedEvent := func(obj interface{}) bool {
		if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = tombstone.Obj
		}
		secret, _ := obj.(*corev1.Secret)
		return Managed(secret)
	}
	signal := func() {
		select {
		case c.dirty <- struct{}{}:
		default:
		}
	}
	c.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if managedEvent(obj) {
				signal()
			}
		},
		UpdateFunc: func(old, new interface{}) {
			if managedEvent(old) || managedEvent(new) {
				signal()
			}
		},
		DeleteFunc: func(obj interface{}) {
			if managedEvent(obj) {
				signal()
			}
		},
	})
	return c
}

// Run waits for the Secret informer and reconciles until ctx is canceled.
// Call it once per Controller. Periodic refresh catches remote catalog writes
// even when there is no new local Secret event.
func (c *Controller) Run(ctx context.Context) {
	if !cache.WaitForCacheSync(ctx.Done(), c.informer.HasSynced) {
		return
	}
	refresh := func() {
		if err := c.refresh(ctx); err != nil && ctx.Err() == nil {
			klog.ErrorS(err, "Failed to refresh certificate sync plan")
		}
	}
	refresh()
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	var pending <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
		case <-c.dirty:
			if pending == nil {
				pending = time.After(eventDebounce)
			}
		case <-pending:
			pending = nil
			refresh()
		}
	}
}

// Snapshot returns the last successfully published plan, or nil before the
// first successful reconciliation. Refresh errors leave the previous plan intact.
func (c *Controller) Snapshot() *Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot
}

func (c *Controller) refresh(ctx context.Context) error {
	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.reconcile(ctx)
	})
}

type sourceState struct {
	exists  bool
	uid     types.UID
	version string
	managed bool
	route   route
}

func stateOf(secret *corev1.Secret) sourceState {
	if secret == nil {
		return sourceState{}
	}
	state := sourceState{exists: true, uid: secret.UID, version: secret.ResourceVersion, managed: Managed(secret)}
	if state.managed {
		node, directed := secret.Labels[constants.NodeName]
		state.route = route{
			Namespace:  secret.Namespace,
			Name:       secret.Name,
			AppName:    secret.Labels[constants.AppName],
			Domain:     secret.Labels[constants.Domain],
			NodeScoped: directed,
			NodeName:   node,
		}
	}
	return state
}

func (c *Controller) reconcile(ctx context.Context) error {
	previous := c.Snapshot()
	catalog, err := readCatalog(ctx, c.client.CoreV1().ConfigMaps(c.namespace))
	if err != nil {
		return err
	}
	bySource := make(map[sourceKey][]route)
	for r := range catalog.routes {
		key := r.source()
		bySource[key] = append(bySource[key], r)
	}
	if previous != nil {
		// A normal CAS append cannot remove a registered route. Refuse to
		// silently lose its tombstone if a shard was edited or removed.
		for _, p := range previous.plans {
			for _, r := range p.routes {
				if _, ok := catalog.routes[r]; !ok {
					return fmt.Errorf("certificate route catalog lost a registered route for Secret %s/%s", p.key.namespace, p.key.name)
				}
			}
		}
	}

	secrets, err := c.lister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list cached Secrets: %w", err)
	}
	observed := make(map[sourceKey]*corev1.Secret)
	for _, secret := range secrets {
		key := sourceKey{namespace: secret.Namespace, name: secret.Name}
		if _, historic := bySource[key]; historic || Managed(secret) {
			observed[key] = secret
			if !historic {
				bySource[key] = nil
			}
		}
	}
	keys := make([]sourceKey, 0, len(bySource))
	for key := range bySource {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].namespace != keys[j].namespace {
			return keys[i].namespace < keys[j].namespace
		}
		return keys[i].name < keys[j].name
	})

	next := &Snapshot{revision: 1, bySource: make(map[sourceKey]*sourcePlan, len(keys))}
	if previous != nil {
		next.revision = previous.revision + 1
	}
	changed := previous == nil
	var pending []route
	for _, key := range keys {
		routes := bySource[key]
		sortRoutes(routes)
		var old *sourcePlan
		if previous != nil {
			old = previous.bySource[key]
		}
		if old != nil && old.state == stateOf(observed[key]) && equalRoutes(old.routes, routes) {
			next.add(old)
			continue
		}

		// A catalog from another writer may be newer than our informer. A
		// most-recent GET prevents treating lag as a deletion or reverting to
		// an obsolete scope. Confirm once at startup or on a newly observed
		// source/history change, then reuse while cache and verified state
		// agree. If they disagree, recheck until the informer catches up.
		// This is not a transaction across Secrets and ConfigMaps: changes
		// after a GET are handled by the next informer event/periodic refresh.
		secret, err := c.client.CoreV1().Secrets(key.namespace).Get(ctx, key.name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			secret = nil
		} else if err != nil {
			return fmt.Errorf("confirm certificate source Secret %s/%s: %w", key.namespace, key.name, err)
		}
		state := stateOf(secret)
		if state.managed {
			if _, registered := catalog.routes[state.route]; !registered {
				pending = append(pending, state.route)
				routes = append(routes, state.route)
				sortRoutes(routes)
			}
		} else {
			secret = nil
		}
		if len(routes) == 0 {
			continue
		}
		if old != nil && old.state == state && equalRoutes(old.routes, routes) {
			next.add(old)
			continue
		}
		changed = true
		next.add(&sourcePlan{key: key, routes: routes, state: state, live: secret, changed: next.revision})
	}
	if !changed {
		return nil
	}
	// Register before making any live Secret or tombstone visible to sessions.
	// A partial catalog write is harmless: no routes are ever removed, and a
	// failed pass never replaces the last successfully published plan.
	if err := catalog.register(ctx, pending); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.snapshot = next
	c.mu.Unlock()
	return nil
}

func sortRoutes(routes []route) {
	sort.Slice(routes, func(i, j int) bool {
		a, b := routes[i], routes[j]
		if a.AppName != b.AppName {
			return a.AppName < b.AppName
		}
		if a.Domain != b.Domain {
			return a.Domain < b.Domain
		}
		if a.NodeScoped != b.NodeScoped {
			return !a.NodeScoped
		}
		return a.NodeName < b.NodeName
	})
}

func equalRoutes(a, b []route) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
