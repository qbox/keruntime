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
	refreshInterval    = 15 * time.Second
	eventDebounce      = time.Second
	managedSecretIndex = "certsyncManagedByNamespace"
	// For bulk changes, amortize authoritative reads across each namespace.
	// For small changes, GET avoids fetching unrelated Secrets from the API.
	bulkConfirmation = 16
	secretPageSize   = 500
)

// Managed reports whether a Secret belongs to certificate sync. Scope is not
// part of ownership: an absent nodeName broadcasts, an explicit empty nodeName
// targets no node, and a non-empty nodeName targets only that node.
func Managed(secret *corev1.Secret) bool {
	return secret != nil && secret.Labels[constants.ConfigType] == constants.Native &&
		secret.Labels[constants.AppName] != "" && secret.Labels[constants.Domain] != ""
}

// Controller publishes immutable certificate delivery plans. The supplied
// informer must cover the configured Secret namespaces and be started by the
// caller. The durable catalog is stored only in its configured namespace.
type Controller struct {
	namespace        string
	client           kubernetes.Interface
	informer         cache.SharedIndexInformer
	lister           corev1lister.SecretLister
	indexed          bool
	sourceNamespaces map[string]struct{}
	routeLimit       int
	reportStatus     func(bool)
	dirty            chan struct{}

	catalog  *catalog // Only accessed by the reconciliation goroutine.
	mu       sync.RWMutex
	snapshot *Snapshot
}

// Option configures a certificate sync controller before it starts.
type Option func(*Controller)

// WithSourceNamespaces limits delivery to the given Secret namespaces. Existing
// catalog history outside the allowlist is retained but not delivered. Without
// this option all namespaces are allowed; an explicit empty allowlist owns none.
func WithSourceNamespaces(namespaces []string) Option {
	allowed := make(map[string]struct{}, len(namespaces))
	for _, namespace := range namespaces {
		if namespace != corev1.NamespaceAll {
			allowed[namespace] = struct{}{}
		}
	}
	return func(c *Controller) { c.sourceNamespaces = allowed }
}

// WithRouteLimit applies a total catalog route limit divided among shard buckets.
// All replicas writing the same catalog must use the same limit. A nonpositive
// limit leaves the catalog unlimited.
func WithRouteLimit(limit int) Option {
	return func(c *Controller) { c.routeLimit = limit }
}

// WithStatusReporter runs report synchronously with false on startup and with
// the outcome of each refresh. A partially successful quota-limited refresh is
// reported as unhealthy even though its snapshot may be published.
func WithStatusReporter(report func(healthy bool)) Option {
	return func(c *Controller) { c.reportStatus = report }
}

// New constructs a certificate sync controller. It does not start the informer
// or access the API server. Construct it before starting the informer to enable
// indexed Secret discovery.
func New(namespace string, client kubernetes.Interface, secretInformer corev1informer.SecretInformer, opts ...Option) *Controller {
	c := &Controller{
		namespace: namespace,
		client:    client,
		informer:  secretInformer.Informer(),
		lister:    secretInformer.Lister(),
		dirty:     make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(c)
	}
	if err := c.informer.AddIndexers(cache.Indexers{managedSecretIndex: func(obj interface{}) ([]string, error) {
		secret, _ := obj.(*corev1.Secret)
		if !Managed(secret) {
			return nil, nil
		}
		return []string{secret.Namespace, corev1.NamespaceAll}, nil
	}}); err == nil {
		c.indexed = true
	} else {
		klog.V(2).InfoS("Using filtered Secret lister for certificate sync", "reason", err)
	}
	if c.reportStatus != nil {
		c.reportStatus(false)
	}
	managedEvent := func(obj interface{}) bool {
		if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
			obj = tombstone.Obj
		}
		secret, _ := obj.(*corev1.Secret)
		return Managed(secret) && c.ownsNamespace(secret.Namespace)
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
			klog.ErrorS(err, "Certificate sync refresh is degraded")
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
			pending = nil // This refresh also covers any already coalesced events.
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

// Snapshot returns the last published plan, or nil before the first successful
// reconciliation. API and validation errors leave the previous plan intact;
// quota-limited reconciliations can still publish admitted sources.
func (c *Controller) Snapshot() *Snapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot
}

func (c *Controller) refresh(ctx context.Context) error {
	attempt := &refreshAttempt{
		confirmed: make(map[sourceKey]confirmation),
		listed:    make(map[string]bool),
	}
	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.reconcile(ctx, attempt)
	})
	if c.reportStatus != nil {
		c.reportStatus(err == nil)
	}
	return err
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

// Each CAS attempt relists the catalog, but most source confirmations remain
// valid. An informer change or new history other than the route just confirmed
// is evidence of a possible concurrent change and requires a fresh read.
type refreshAttempt struct {
	confirmed map[sourceKey]confirmation
	listed    map[string]bool
}

type confirmation struct {
	cached sourceState
	routes []route
	state  sourceState
	live   *corev1.Secret
}

func (f confirmation) covers(cached sourceState, routes []route) bool {
	if f.cached != cached {
		return false
	}
	if equalRoutes(f.routes, routes) {
		return true
	}
	if !f.state.managed || len(routes) != len(f.routes)+1 {
		return false
	}
	i := 0
	for _, r := range routes {
		if i < len(f.routes) && r == f.routes[i] {
			i++
		} else if r != f.state.route {
			return false
		}
	}
	return i == len(f.routes)
}

type sourceInput struct {
	key          sourceKey
	old          *sourcePlan
	confirmation // The current observation and, once confirmed, the desired state.
}

func (s *sourceInput) confirm(secret *corev1.Secret) {
	s.state = stateOf(secret)
	if s.state.managed {
		s.live = secret
	}
}

func (c *Controller) ownsNamespace(namespace string) bool {
	if c.sourceNamespaces == nil {
		return true
	}
	_, owns := c.sourceNamespaces[namespace]
	return owns
}

func (c *Controller) cachedSources(catalog *catalog) (map[sourceKey]sourceState, error) {
	observed := make(map[sourceKey]sourceState, len(catalog.bySource))
	selector := labels.SelectorFromSet(labels.Set{constants.ConfigType: constants.Native})
	addManaged := func(namespace string) error {
		add := func(secret *corev1.Secret) {
			if Managed(secret) {
				observed[sourceKey{namespace: secret.Namespace, name: secret.Name}] = stateOf(secret)
			}
		}
		if c.indexed {
			objects, err := c.informer.GetIndexer().ByIndex(managedSecretIndex, namespace)
			if err != nil {
				return err
			}
			for _, object := range objects {
				add(object.(*corev1.Secret))
			}
		} else {
			var secrets []*corev1.Secret
			var err error
			if namespace == corev1.NamespaceAll {
				secrets, err = c.lister.List(selector)
			} else {
				secrets, err = c.lister.Secrets(namespace).List(selector)
			}
			if err != nil {
				return err
			}
			for _, secret := range secrets {
				add(secret)
			}
		}
		return nil
	}
	if c.sourceNamespaces == nil {
		if err := addManaged(corev1.NamespaceAll); err != nil {
			return nil, fmt.Errorf("list cached managed Secrets: %w", err)
		}
	} else {
		for namespace := range c.sourceNamespaces {
			if err := addManaged(namespace); err != nil {
				return nil, fmt.Errorf("list cached managed Secrets in %s: %w", namespace, err)
			}
		}
	}
	for key := range catalog.bySource {
		if _, managed := observed[key]; managed || !c.ownsNamespace(key.namespace) {
			continue
		}
		// Include unmanaged replacements at historic names. Omitting them
		// would confuse a legacy-only tombstone with a normal Secret delete.
		secret, err := c.lister.Secrets(key.namespace).Get(key.name)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read cached Secret %s/%s: %w", key.namespace, key.name, err)
		}
		observed[key] = stateOf(secret)
	}
	return observed, nil
}

func (c *Controller) confirmNamespace(ctx context.Context, namespace string, inputs []*sourceInput, list bool) error {
	client := c.client.CoreV1().Secrets(namespace)
	if !list {
		for _, input := range inputs {
			secret, err := client.Get(ctx, input.key.name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				secret = nil
			} else if err != nil {
				return fmt.Errorf("confirm certificate source Secret %s/%s: %w", namespace, input.key.name, err)
			}
			input.confirm(secret)
		}
		return nil
	}
	wanted := make(map[string]*sourceInput, len(inputs))
	for _, input := range inputs {
		wanted[input.key.name] = input
	}
	// An unfiltered most-recent List distinguishes absent Secrets from
	// unmanaged replacements at the same name. Continue tokens retain the
	// initial consistent view across pages. Only keep source objects we need.
	opts := metav1.ListOptions{Limit: secretPageSize}
	for {
		page, err := client.List(ctx, opts)
		if err != nil {
			return fmt.Errorf("confirm certificate sources in namespace %s: %w", namespace, err)
		}
		for i := range page.Items {
			secret := &page.Items[i]
			if input := wanted[secret.Name]; input != nil {
				// Copy the struct so a reference to a matching Secret doesn't
				// retain the backing array of unrelated Secrets in the page.
				copy := *secret
				input.confirm(&copy)
				delete(wanted, secret.Name)
			}
		}
		if page.Continue == "" || len(wanted) == 0 {
			return nil
		}
		opts.Continue = page.Continue
	}
}

func (c *Controller) reconcile(ctx context.Context, attempt *refreshAttempt) error {
	previous := c.Snapshot()
	configMaps := c.client.CoreV1().ConfigMaps(c.namespace)
	catalog, err := readCatalog(ctx, configMaps, c.catalog)
	if err != nil {
		return err
	}
	if previous != nil {
		// The last snapshot may include successful appends that aren't yet in
		// the decoded read cache. Do not silently lose any of their tombstones.
		for _, p := range previous.plans {
			for _, r := range p.routes {
				if _, ok := catalog.routes[r]; !ok {
					return lostCatalogRoute(p.key)
				}
			}
		}
	}
	c.catalog = catalog

	observed, err := c.cachedSources(catalog)
	if err != nil {
		return err
	}
	keys := make([]sourceKey, 0, len(observed))
	for key := range observed {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].namespace != keys[j].namespace {
			return keys[i].namespace < keys[j].namespace
		}
		return keys[i].name < keys[j].name
	})

	inputs := make([]sourceInput, len(keys))
	var needed []*sourceInput
	for i, key := range keys {
		input := &inputs[i]
		input.key, input.cached, input.routes = key, observed[key], catalog.bySource[key]
		if previous != nil {
			input.old = previous.bySource[key]
		}
		if old := input.old; old != nil && old.state == input.cached && equalRoutes(old.routes, input.routes) &&
			(!old.state.managed || old.live != nil) {
			input.state, input.live = old.state, old.live
		} else if verified, ok := attempt.confirmed[key]; ok && verified.covers(input.cached, input.routes) {
			input.state, input.live = verified.state, verified.live
		} else {
			needed = append(needed, input)
		}
	}
	// A catalog from another replica may be newer than the local informer.
	// Confirm after reading it rather than interpreting watch lag as absence.
	// This is not a transaction: changes after confirmation are handled by a
	// subsequent informer event or periodic refresh.
	for len(needed) != 0 {
		namespace := needed[0].key.namespace
		n := 1
		for n < len(needed) && needed[n].key.namespace == namespace {
			n++
		}
		list := (previous == nil && !attempt.listed[namespace]) || n >= bulkConfirmation
		if err := c.confirmNamespace(ctx, namespace, needed[:n], list); err != nil {
			return err
		}
		attempt.listed[namespace] = attempt.listed[namespace] || list
		for _, input := range needed[:n] {
			attempt.confirmed[input.key] = input.confirmation
		}
		needed = needed[n:]
	}

	var pending []route
	for _, input := range inputs {
		if input.state.managed {
			if _, registered := catalog.routes[input.state.route]; !registered {
				pending = append(pending, input.state.route)
			}
		}
	}
	// Register before making any live Secret or tombstone visible to sessions.
	// Failed writes leave the last plan intact. Quota rejects only new routes:
	// rotations and deletions of previously admitted routes still proceed.
	registered, err := catalog.register(ctx, configMaps, pending, c.routeLimit)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next := &Snapshot{revision: 1, bySource: make(map[sourceKey]*sourcePlan, len(keys))}
	if previous != nil {
		next.revision = previous.revision + 1
	}
	changed := previous == nil
	for _, input := range inputs {
		routes, live := input.routes, input.live
		if input.state.managed {
			r := input.state.route
			if _, added := registered.added[r]; added {
				routes = append(append([]route(nil), routes...), r)
				sortRoutes(routes)
			} else if _, exists := catalog.routes[r]; !exists {
				live = nil
			}
		}
		if len(routes) == 0 {
			continue
		}
		if old := input.old; old != nil && old.state == input.state && equalRoutes(old.routes, routes) && (old.live == nil) == (live == nil) {
			next.add(old)
			continue
		}
		changed = true
		next.add(&sourcePlan{key: input.key, routes: routes, state: input.state, live: live, changed: next.revision})
	}
	if changed {
		c.mu.Lock()
		c.snapshot = next
		c.mu.Unlock()
	}
	if registered.overfull || registered.blocked > 0 {
		return fmt.Errorf("certificate route catalog quota (limit %d): %d new routes blocked; existing history above a bucket's share: %t",
			c.routeLimit, registered.blocked, registered.overfull)
	}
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
