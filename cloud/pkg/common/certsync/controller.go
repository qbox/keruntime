// Package certsync reconciles native certificate Secrets for CloudCore edge
// sessions. It persists route history, not certificate data or node progress.
package certsync

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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
	nativeSecrets    = constants.ConfigType + "=" + constants.Native
	nonNativeSecrets = constants.ConfigType + "!=" + constants.Native
)

// Managed reports whether a Secret belongs to certificate sync. Scope is not
// part of ownership: an absent nodeName broadcasts, an explicit empty nodeName
// targets no node, and a non-empty nodeName targets only that node.
func Managed(secret *corev1.Secret) bool {
	return secret != nil && secret.Labels[constants.ConfigType] == constants.Native &&
		secret.Labels[constants.AppName] != "" && secret.Labels[constants.Domain] != ""
}

func validCertificatePayload(secret *corev1.Secret) bool {
	// AppSD uses cert/key, including in existing Opaque Secrets. Also
	// support Kubernetes TLS objects without requiring AppSD to migrate.
	return len(secret.Data["cert"]) != 0 && len(secret.Data["key"]) != 0 ||
		secret.Type == corev1.SecretTypeTLS && len(secret.Data[corev1.TLSCertKey]) != 0 && len(secret.Data[corev1.TLSPrivateKeyKey]) != 0
}

// Controller publishes immutable certificate delivery plans. The supplied
// informer must cover the configured Secret namespaces and be started by the
// caller. The durable catalog is stored only in its configured namespace.
type Controller struct {
	sourceGeneration   uint64 // atomically incremented by informer events
	namespace          string
	client             kubernetes.Interface
	informer           cache.SharedIndexInformer
	lister             corev1lister.SecretLister
	indexed            bool
	sourceNamespaces   map[string]struct{}
	historyOnly        bool
	routeLimit         int
	reportStatus       func(bool)
	reportLegacyStatus func(LegacyBroadcastJournalStatus)
	dirty              chan struct{}

	// Only accessed by the reconciliation goroutine.
	catalog           *catalog
	legacyRouteCount  int
	settledCatalog    *catalog
	settledGeneration uint64
	mu                sync.RWMutex
	// Published with the snapshot for journal admission. Never contains Secret data.
	blocked   map[sourceKey]confirmation
	snapshot  *Snapshot
	allowLive bool // False after a failed refresh that could not validate the catalog.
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

// WithRouteLimit applies a total catalog route limit divided among hash buckets.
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
	} else if _, lookupErr := c.informer.GetIndexer().IndexKeys(managedSecretIndex, namespace); lookupErr == nil {
		// The certificate stream and legacy journal share the Secret informer.
		// Either controller can register their common index first.
		c.indexed = true
	} else {
		klog.V(2).InfoS("Using filtered Secret lister for certificate sync", "reason", err)
	}
	if c.reportStatus != nil {
		c.reportStatus(false)
	}
	if c.reportLegacyStatus != nil {
		c.reportLegacyStatus(LegacyBroadcastJournalStatus{})
	}

	signal := func() {
		atomic.AddUint64(&c.sourceGeneration, 1)
		select {
		case c.dirty <- struct{}{}:
		default:
		}
	}
	c.informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(obj interface{}) {
			if c.sourceEvent(obj) {
				signal()
			}
		},
		UpdateFunc: func(old, new interface{}) {
			if c.sourceEvent(old) || c.sourceEvent(new) {
				signal()
			}
		},
		DeleteFunc: func(obj interface{}) {
			if c.sourceEvent(obj) {
				signal()
			}
		},
	})
	return c
}

// sourceEvent also watches otherwise unmanaged replacements at known
// historical names. A change there can change the type of a tombstone.
func (c *Controller) sourceEvent(obj interface{}) bool {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if _, typed := tombstone.Obj.(*corev1.Secret); !typed {
			namespace, name, err := cache.SplitMetaNamespaceKey(tombstone.Key)
			return err == nil && c.hasHistory(namespace, name)
		}
		obj = tombstone.Obj
	}
	secret, ok := obj.(*corev1.Secret)
	return ok && secret != nil && ((Managed(secret) && c.ownsNamespace(secret.Namespace)) || c.hasHistory(secret.Namespace, secret.Name))
}

func (c *Controller) hasHistory(namespace, name string) bool {
	if plan := c.Snapshot(); plan != nil {
		return plan.bySource[sourceKey{namespace: namespace, name: name}] != nil
	}
	return false
}

// CanDeliverLive confirms that the current plan and informer still agree
// about the key, and that the last refresh validated its durable routes.
func (c *Controller) CanDeliverLive(id SourceID, revision uint64) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.allowLive || c.snapshot == nil || c.lister == nil {
		return false
	}
	p := c.snapshot.bySource[sourceKey{namespace: id.Namespace, name: id.Name}]
	if p == nil || p.changed > revision || p.live == "" {
		return false
	}
	secret, err := c.lister.Secrets(id.Namespace).Get(id.Name)
	return err == nil && stateOf(secret) == p.state
}

// ProtectUnmanagedReplacement consults the same informer used by the legacy
// delivery path. It guards pending typed deletes while refresh is debouncing.
func (c *Controller) ProtectUnmanagedReplacement(id SourceID) bool {
	if c.lister == nil {
		return false
	}
	secret, err := c.lister.Secrets(id.Namespace).Get(id.Name)
	return err == nil && !Managed(secret)
}

// Run waits for the Secret informer and reconciles until ctx is canceled.
// Call it once per Controller. Periodic refresh catches remote catalog writes
// even when there is no new local Secret event.
func (c *Controller) Run(ctx context.Context) {
	if !cache.WaitForCacheSync(ctx.Done(), c.informer.HasSynced) {
		return
	}
	var legacyQuotaBlocked bool
	refresh := func() {
		err := c.refreshObserved(ctx, true)
		_, quotaOnly := err.(catalogQuotaError)
		if c.historyOnly && quotaOnly {
			if !legacyQuotaBlocked {
				klog.InfoS("Legacy certificate journal quota is blocking new routes", "reason", err.Error())
			}
			legacyQuotaBlocked = true
			return
		}
		legacyQuotaBlocked = false
		if err != nil && ctx.Err() == nil {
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
	return c.refreshObserved(ctx, false)
}

func (c *Controller) refreshObserved(ctx context.Context, skipStable bool) error {
	attempt := &refreshAttempt{
		confirmed:  make(map[sourceKey]confirmation),
		listed:     make(map[string]bool),
		skipStable: skipStable, generation: atomic.LoadUint64(&c.sourceGeneration),
	}
	err := retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return c.reconcile(ctx, attempt)
	})
	if err != nil {
		c.settledCatalog = nil
		if _, quotaOnly := err.(catalogQuotaError); !quotaOnly {
			c.mu.Lock()
			c.allowLive = false
			c.mu.Unlock()
		}
	}
	if c.reportStatus != nil {
		c.reportStatus(err == nil)
	}
	if c.reportLegacyStatus != nil {
		_, quotaOnly := err.(catalogQuotaError)
		c.reportLegacyStatus(LegacyBroadcastJournalStatus{
			Healthy: err == nil || quotaOnly, QuotaBlocked: quotaOnly, Routes: c.legacyRouteCount,
		})
	}
	return err
}

type sourceState struct {
	exists      bool
	uid         types.UID
	version     string
	managed     bool
	deliverable bool
	route       route
}

func stateOf(secret *corev1.Secret) sourceState {
	if secret == nil {
		return sourceState{}
	}
	state := sourceState{exists: true, uid: secret.UID, version: secret.ResourceVersion, managed: Managed(secret)}
	if state.managed {
		state.deliverable = validCertificatePayload(secret)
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
	skipStable bool
	generation uint64
	confirmed  map[sourceKey]confirmation
	listed     map[string]bool
}

type confirmation struct {
	cached        sourceState
	binding       binding
	routes        []route
	state         sourceState
	live          secretWireBody
	absentThrough uint64
}

func (f confirmation) covers(cached sourceState, routes []route, active binding) bool {
	if f.cached != cached || f.binding != active {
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

func (s *sourceInput) confirm(secret *corev1.Secret, historyOnly bool) error {
	s.state = stateOf(secret)
	if !s.state.deliverable {
		return nil
	}
	if historyOnly {
		if !legacyBroadcastRoute(s.state.route) {
			return nil
		}
		// The planner needs an admission marker, not a serialized Secret.
		// History-only snapshots categorically cannot deliver live bodies.
		s.live = "history-only"
		return nil
	}
	var err error
	s.live, err = encodeLiveSecret(secret)
	return err
}

func (c *Controller) canAdmitRoute(s sourceState) bool {
	return s.deliverable && (!c.historyOnly || legacyBroadcastRoute(s.route))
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

func (c *Controller) reconcile(ctx context.Context, attempt *refreshAttempt) error {
	previous := c.Snapshot()
	core := c.client.CoreV1()
	configMaps := core.ConfigMaps(c.namespace)
	catalog, err := readCatalogWithMetadata(ctx, configMaps, c.catalog, core.RESTClient(), c.namespace)
	if err != nil {
		return err
	}
	// Always read catalog metadata for remote writes. Reuse the verified
	// plan only if neither the catalog nor observed sources changed.
	if attempt.skipStable && catalog == c.settledCatalog && attempt.generation == c.settledGeneration &&
		attempt.generation == atomic.LoadUint64(&c.sourceGeneration) {
		return nil
	}
	if previous != nil {
		// The last snapshot may include successful appends that aren't yet in
		// the decoded read cache. Do not silently lose any of their tombstones.
		for _, p := range previous.plans {
			if p.binding != (binding{}) && catalog.bindings.bySource[p.key] == (binding{}) {
				return lostCatalogBinding(p.key)
			}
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
	sort.Slice(keys, func(i, j int) bool { return keys[i].less(keys[j]) })

	quota := catalog.quota(c.routeLimit, c.ownsNamespace)
	inputs := make([]sourceInput, len(keys))
	var needed []*sourceInput
	for i, key := range keys {
		input := &inputs[i]
		input.key, input.cached, input.routes = key, observed[key], catalog.bySource[key]
		input.binding = catalog.bindings.bySource[key]
		if previous != nil {
			input.old = previous.bySource[key]
		}
		if old := input.old; old != nil && old.state == input.cached && old.binding == input.binding && equalRoutes(old.routes, input.routes) &&
			(!c.canAdmitRoute(old.state) || old.live != "") &&
			(!c.historyOnly || old.state.exists || old.absentThrough != 0) {
			input.state, input.live, input.absentThrough = old.state, old.live, old.absentThrough
		} else if blocked, ok := c.blocked[key]; ok && blocked.cached == input.cached && blocked.binding == input.binding && equalRoutes(blocked.routes, input.routes) &&
			quota.blocks(blocked.state.route.bucket(), 0) {
			if _, admitted := catalog.routes[blocked.state.route]; !admitted {
				input.state = blocked.state
				continue
			}
			// Even when the bucket is full, a remotely admitted route needs
			// a fresh confirmation to obtain its live body.
			needed = append(needed, input)
		} else if verified, ok := attempt.confirmed[key]; ok && verified.covers(input.cached, input.routes, input.binding) {
			input.state, input.live, input.absentThrough = verified.state, verified.live, verified.absentThrough
		} else {
			needed = append(needed, input)
		}
	}
	// For incremental updates, compare the wanted set to the known native
	// population, not a fixed threshold that makes 16 updates fetch 10k bodies.
	// Count native Secrets in the informer, including unmanaged objects.
	selector := labels.SelectorFromSet(labels.Set{constants.ConfigType: constants.Native})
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
		list := previous == nil && !attempt.listed[namespace]
		if !list && n >= bulkConfirmation {
			native, err := c.lister.Secrets(namespace).List(selector)
			if err != nil {
				return err
			}
			list = n >= (len(native)+3)/4
		}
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
		if c.canAdmitRoute(input.state) {
			if _, registered := catalog.routes[input.state.route]; !registered {
				pending = append(pending, input.state.route)
			}
		}
	}
	// Register before making any live Secret or tombstone visible to sessions.
	// Failed writes leave the last plan intact. Quota rejects only new routes:
	// rotations and deletions of previously admitted routes still proceed.
	registered, err := catalog.register(ctx, configMaps, pending, quota)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next := &Snapshot{revision: 1, historyOnly: c.historyOnly, bySource: make(map[sourceKey]*sourcePlan, len(keys))}
	if previous != nil {
		next.revision = previous.revision + 1
	}
	changed := previous == nil
	var blocked map[sourceKey]confirmation
	var bindingUpdates []binding
	for _, input := range inputs {
		routes, live := input.routes, input.live
		active := input.binding
		var preserved route
		var rejected bool
		if c.canAdmitRoute(input.state) {
			r := input.state.route
			if _, added := registered.added[r]; added {
				routes = append(append([]route(nil), routes...), r)
				sortRoutes(routes)
			} else if _, exists := catalog.routes[r]; !exists {
				rejected = true
				live = ""
			}
		}
		if live != "" && input.state.uid != "" {
			active = binding{Route: input.state.route, UID: input.state.uid}
		} else if input.state.managed && (rejected || !input.state.deliverable) {
			// Do not revoke the last valid suffix just because a rotation
			// was blocked or has an incomplete payload. Prefer our last
			// admitted route while running; cold starts use the durable binding.
			if old := input.old; old != nil && old.state.uid == input.state.uid &&
				old.state.route.NodeScoped == input.state.route.NodeScoped &&
				old.state.route.NodeName == input.state.route.NodeName {
				if old.preserved.AppName != "" {
					preserved = old.preserved
				} else if old.binding.preserves(input.state) {
					preserved = old.binding.Route
				}
			}
			if preserved.AppName == "" && active.preserves(input.state) {
				preserved = active.Route
			}
			if !active.preserves(input.state) {
				active = active.inactive()
			}
		} else {
			// True removals and scope/UID changes still revoke old keys.
			// Retire the durable pointer before publishing any deletes.
			active = active.inactive()
		}
		if active != input.binding {
			bindingUpdates = append(bindingUpdates, active)
		}
		if rejected && input.state == input.cached {
			if blocked == nil {
				blocked = make(map[sourceKey]confirmation)
			}
			blocked[input.key] = confirmation{cached: input.cached, state: input.state, routes: routes, binding: active}
		}
		if len(routes) == 0 {
			continue
		}
		if old := input.old; old != nil && old.state == input.state && old.binding == active &&
			old.preserved == preserved && equalRoutes(old.routes, routes) && (old.live == "") == (live == "") &&
			old.absentThrough == input.absentThrough {
			next.add(old)
			continue
		}
		changed = true
		next.add(&sourcePlan{key: input.key, routes: routes, state: input.state, live: live, changed: next.revision,
			binding: active, preserved: preserved, absentThrough: input.absentThrough})
	}
	if err := catalog.bindings.update(ctx, configMaps, bindingUpdates); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if changed {
		next.indexRecipients()
	}
	c.mu.Lock()
	c.blocked = blocked
	if changed {
		c.snapshot = next
	}
	c.allowLive = true
	c.mu.Unlock()
	if c.historyOnly {
		c.legacyRouteCount = len(catalog.routes) + len(registered.added)
	}
	if registered.overfull || registered.blocked > 0 {
		return catalogQuotaError{fmt.Errorf("certificate route catalog quota (limit %d): %d new routes blocked; existing history above a bucket's share: %t",
			c.routeLimit, registered.blocked, registered.overfull)}
	}
	if len(registered.added) == 0 && len(bindingUpdates) == 0 {
		c.settledCatalog, c.settledGeneration = catalog, attempt.generation
	} else {
		c.settledCatalog = nil // Read back our writes before considering it stable.
	}
	return nil
}

type catalogQuotaError struct{ error }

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
