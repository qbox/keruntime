package certsync

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

const (
	catalogPrefix  = "kubeedge-certsync-routes-"
	catalogLabel   = "certsync.kubeedge.io/catalog"
	catalogVersion = "routes-v1"
	catalogDataKey = "routes.json"
	catalogBuckets = 32
	// All fields are bounded Kubernetes names or label values. This leaves
	// ample room below the ConfigMap size limit even with maximum-size routes.
	catalogPageSize = 512
)

// CatalogName reports whether a name uses the catalog's reserved prefix.
// Use CatalogObjectInNamespace when deciding whether to exclude a ConfigMap from delivery.
func CatalogName(name string) bool {
	return strings.HasPrefix(name, catalogPrefix)
}

// isCatalogObject reports whether a ConfigMap is marked as a route catalog
// shard. An ordinary ConfigMap with the same name prefix remains eligible for
// normal delivery. Malformed marked shards are still internal objects.
func isCatalogObject(cm *corev1.ConfigMap) bool {
	return cm != nil && CatalogName(cm.Name) && (cm.Labels[catalogLabel] == catalogVersion || cm.Labels[catalogLabel] == bindingVersion)
}

// CatalogObjectInNamespace identifies internal ConfigMaps only in the active catalog namespace.
func CatalogObjectInNamespace(cm *corev1.ConfigMap, namespace string) bool {
	return namespace != "" && cm != nil && cm.Namespace == namespace && isCatalogObject(cm)
}

type sourceKey struct {
	namespace, name string
}

func (k sourceKey) less(other sourceKey) bool {
	return k.namespace < other.namespace || (k.namespace == other.namespace && k.name < other.name)
}

func (k sourceKey) id() SourceID {
	return SourceID{Namespace: k.namespace, Name: k.name}
}

// route contains only the information needed to replay a deletion. A route
// is independent of the Secret's UID, resource version and certificate data.
type route struct {
	Namespace  string `json:"namespace"`
	Name       string `json:"name"`
	AppName    string `json:"appName"`
	Domain     string `json:"domain"`
	NodeScoped bool   `json:"nodeScoped,omitempty"`
	NodeName   string `json:"nodeName,omitempty"`
}

func (r route) source() sourceKey {
	return sourceKey{namespace: r.Namespace, name: r.Name}
}

func (r route) matches(node string) bool {
	return node != "" && (!r.NodeScoped || r.NodeName == node)
}

func (r route) valid() bool {
	return len(validation.IsDNS1123Label(r.Namespace)) == 0 &&
		len(validation.IsDNS1123Subdomain(r.Name)) == 0 &&
		r.AppName != "" && len(validation.IsValidLabelValue(r.AppName)) == 0 &&
		r.Domain != "" && len(validation.IsValidLabelValue(r.Domain)) == 0 &&
		(r.NodeScoped || r.NodeName == "") && len(validation.IsValidLabelValue(r.NodeName)) == 0
}

func (r route) bucket() int {
	// The separators cannot occur in any of the fields.
	scope := "/broadcast"
	if r.NodeScoped {
		scope = "/directed/" + r.NodeName
	}
	hash := sha256.Sum256([]byte(r.Namespace + "/" + r.Name + "/" + r.AppName + "/" + r.Domain + scope))
	return int(hash[0]) % catalogBuckets
}

type catalogPage struct {
	object *corev1.ConfigMap
	bucket int
	index  uint32
	routes []route
}

// A read catalog is immutable. CAS appends never change a cached read.
type catalog struct {
	pages           [catalogBuckets][]catalogPage
	namespaceCounts [catalogBuckets]map[string]int
	byName          map[string]catalogPage
	routes          map[route]struct{}
	bySource        map[sourceKey][]route
	bindings        bindings
}

func shardName(bucket int, page uint32) string {
	return fmt.Sprintf("%s%02x-%08x", catalogPrefix, bucket, page)
}

const catalogSelector = catalogLabel + " in (" + catalogVersion + "," + bindingVersion + ")"

// listCatalogPages uses a most-recent, paginated snapshot. For subsequent
// refreshes ask for metadata and GET only pages whose UID or RV changed.
func listCatalogPages(ctx context.Context, client corev1client.ConfigMapInterface, previous *catalog, api rest.Interface, namespace string) ([]*corev1.ConfigMap, error) {
	opts := metav1.ListOptions{LabelSelector: catalogSelector, Limit: 32}
	metadataOnly := previous != nil && api != nil && !isNilRESTClient(api)
	var objects []*corev1.ConfigMap
	var version string
	for {
		var next, rv string
		if metadataOnly {
			data, err := api.Get().Namespace(namespace).Resource("configmaps").
				VersionedParams(&opts, scheme.ParameterCodec).
				SetHeader("Accept", "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1").
				Do(ctx).Raw()
			if err != nil {
				return nil, err
			}
			var page metav1.PartialObjectMetadataList
			if err := json.Unmarshal(data, &page); err != nil {
				return nil, err
			}
			if page.Kind != "PartialObjectMetadataList" || page.APIVersion != "meta.k8s.io/v1" || page.ResourceVersion == "" {
				return nil, fmt.Errorf("unexpected catalog metadata list kind, version or resourceVersion")
			}
			next, rv = page.Continue, page.ResourceVersion
			for i := range page.Items {
				item := &page.Items[i]
				probe := &corev1.ConfigMap{ObjectMeta: item.ObjectMeta}
				if !isCatalogObject(probe) {
					continue
				}
				old := previous.byName[item.Name].object
				if item.Labels[catalogLabel] == bindingVersion {
					old = previous.bindings.byName[item.Name].object
				}
				if matchesCatalogMetadata(old, probe) {
					objects = append(objects, old)
					continue
				}
				current, err := client.Get(ctx, item.Name, metav1.GetOptions{})
				if apierrors.IsNotFound(err) || (err == nil && !matchesCatalogMetadata(current, probe)) {
					// Do not build a plan from an inconsistent cross-page view.
					return nil, apierrors.NewConflict(corev1.Resource("configmaps"), item.Name, fmt.Errorf("catalog shard changed after metadata list"))
				}
				if err != nil {
					return nil, err
				}
				objects = append(objects, current)
			}
		} else {
			page, err := client.List(ctx, opts)
			if err != nil {
				return nil, err
			}
			next, rv = page.Continue, page.ResourceVersion
			for i := range page.Items {
				objects = append(objects, &page.Items[i])
			}
		}
		if opts.Continue == "" {
			version = rv
		} else if rv != version || next == opts.Continue {
			return nil, fmt.Errorf("inconsistent catalog list pagination")
		}
		if next == "" {
			return objects, nil
		}
		opts.Continue = next
	}
}

func isNilRESTClient(api rest.Interface) bool {
	native, ok := api.(*rest.RESTClient)
	return ok && native == nil
}

func matchesCatalogMetadata(object, listed *corev1.ConfigMap) bool {
	return object != nil && listed.UID != "" && listed.ResourceVersion != "" &&
		object.UID == listed.UID && object.ResourceVersion == listed.ResourceVersion &&
		object.Labels[catalogLabel] == listed.Labels[catalogLabel]
}

func readCatalog(ctx context.Context, client corev1client.ConfigMapInterface, previous *catalog) (*catalog, error) {
	return readCatalogWithMetadata(ctx, client, previous, nil, "")
}

func readCatalogWithMetadata(ctx context.Context, client corev1client.ConfigMapInterface, previous *catalog, api rest.Interface, namespace string) (*catalog, error) {
	objects, err := listCatalogPages(ctx, client, previous, api, namespace)
	if err != nil {
		return nil, fmt.Errorf("list certificate route catalog: %w", err)
	}
	c := &catalog{byName: make(map[string]catalogPage, len(objects)), bindings: bindings{byName: make(map[string]bindingPage)}}
	unchanged := previous != nil
	for _, cm := range objects {
		if !isCatalogObject(cm) {
			continue
		}
		if cm.Labels[catalogLabel] == bindingVersion {
			if _, exists := c.bindings.byName[cm.Name]; exists {
				return nil, fmt.Errorf("duplicate certificate binding shard %q", cm.Name)
			}
			if previous != nil && cm.ResourceVersion != "" && cm.UID != "" {
				if old, ok := previous.bindings.byName[cm.Name]; ok && old.object.UID == cm.UID && old.object.ResourceVersion == cm.ResourceVersion {
					c.bindings.byName[cm.Name] = old
					continue
				}
			}
			unchanged = false
			page, err := decodeBindingPage(cm)
			if err != nil {
				return nil, err
			}
			c.bindings.byName[cm.Name] = page
			continue
		}
		if _, exists := c.byName[cm.Name]; exists {
			return nil, fmt.Errorf("duplicate certificate route catalog shard %q", cm.Name)
		}
		if previous != nil && cm.ResourceVersion != "" && cm.UID != "" {
			if old, ok := previous.byName[cm.Name]; ok && old.object.UID == cm.UID && old.object.ResourceVersion == cm.ResourceVersion {
				c.byName[cm.Name] = old
				continue
			}
		}
		unchanged = false
		page, err := decodeCatalogPage(cm)
		if err != nil {
			return nil, err
		}
		c.byName[cm.Name] = page
	}
	if unchanged && len(c.byName) == len(previous.byName) && len(c.bindings.byName) == len(previous.bindings.byName) {
		return previous, nil
	}

	c.routes = make(map[route]struct{})
	c.bySource = make(map[sourceKey][]route)
	for _, page := range c.byName {
		// A decoded page is nonempty and every route was checked against the shard name.
		bucket := page.bucket
		c.pages[bucket] = append(c.pages[bucket], page)
		if c.namespaceCounts[bucket] == nil {
			c.namespaceCounts[bucket] = make(map[string]int)
		}
		for _, r := range page.routes {
			c.namespaceCounts[bucket][r.Namespace]++
			if _, exists := c.routes[r]; exists {
				return nil, fmt.Errorf("duplicate route in certificate route catalog shard %q", page.object.Name)
			}
			c.routes[r] = struct{}{}
			key := r.source()
			c.bySource[key] = append(c.bySource[key], r)
		}
	}
	for bucket, pages := range c.pages {
		sort.Slice(pages, func(i, j int) bool { return pages[i].index < pages[j].index })
		for i, page := range pages {
			if page.index != uint32(i) || (i != len(pages)-1 && len(page.routes) != catalogPageSize) {
				return nil, fmt.Errorf("missing or incomplete certificate route catalog shard in bucket %02x", bucket)
			}
		}
	}
	// Gaps and malformed present shards are always detectable. A deleted
	// tail or whole bucket is only detectable against previously read history.
	if previous != nil {
		for r := range previous.routes {
			if _, exists := c.routes[r]; !exists {
				return nil, lostCatalogRoute(r.source())
			}
		}
	}
	var previousBindings *bindings
	if previous != nil {
		previousBindings = &previous.bindings
	}
	if err := c.bindings.index(c.bySource, c.routes, previousBindings); err != nil {
		return nil, err
	}
	for _, routes := range c.bySource {
		sortRoutes(routes)
	}
	return c, nil
}

func decodeCatalogPage(cm *corev1.ConfigMap) (catalogPage, error) {
	var bucket int
	var index uint32
	if n, _ := fmt.Sscanf(strings.TrimPrefix(cm.Name, catalogPrefix), "%02x-%08x", &bucket, &index); n != 2 ||
		bucket < 0 || bucket >= catalogBuckets || cm.Name != shardName(bucket, index) {
		return catalogPage{}, fmt.Errorf("invalid certificate route catalog shard name %q", cm.Name)
	}
	raw, ok := cm.Data[catalogDataKey]
	if !ok || len(cm.Data) != 1 || len(cm.BinaryData) != 0 {
		return catalogPage{}, fmt.Errorf("invalid data keys in certificate route catalog shard %q", cm.Name)
	}
	var routes []route
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&routes); err != nil || decoder.Decode(new(interface{})) != io.EOF ||
		len(routes) == 0 || len(routes) > catalogPageSize {
		return catalogPage{}, fmt.Errorf("invalid routes in certificate route catalog shard %q", cm.Name)
	}
	for _, r := range routes {
		if !r.valid() || r.bucket() != bucket {
			return catalogPage{}, fmt.Errorf("misplaced or invalid route in certificate route catalog shard %q", cm.Name)
		}
	}
	// Reused pages may outlive their list; don't retain its backing array.
	object := *cm
	return catalogPage{object: &object, bucket: bucket, index: index, routes: routes}, nil
}

func lostCatalogRoute(key sourceKey) error {
	return fmt.Errorf("certificate route catalog lost a registered route for Secret %s/%s", key.namespace, key.name)
}

type registration struct {
	added    map[route]struct{}
	blocked  int
	overfull bool
}

type routeQuota struct {
	limit     int
	available [catalogBuckets]int
	overfull  bool
}

func (c *catalog) quota(limit int, ownsNamespace ...func(string) bool) routeQuota {
	q := routeQuota{limit: limit}
	if limit > 0 {
		for bucket, pages := range c.pages {
			q.available[bucket] = limit / catalogBuckets
			if bucket < limit%catalogBuckets {
				q.available[bucket]++
			}
			if len(ownsNamespace) != 0 {
				for ns, count := range c.namespaceCounts[bucket] {
					if ownsNamespace[0](ns) {
						q.available[bucket] -= count
					}
				}
			} else if last := len(pages) - 1; last >= 0 {
				q.available[bucket] -= last*catalogPageSize + len(pages[last].routes)
			}
			q.overfull = q.overfull || q.available[bucket] < 0
		}
	}
	return q
}

func (q routeQuota) blocks(bucket, pending int) bool {
	return q.limit > 0 && (q.overfull || pending >= q.available[bucket])
}

// register appends routes in bounded batches. Existing pages are updated with
// the resourceVersion read by readCatalog (CAS). Full pages never change. Each
// bucket has a fixed share of the total limit, so replicas with the same limit
// cannot oversubscribe it by concurrently appending to different buckets.
func (c *catalog) register(ctx context.Context, client corev1client.ConfigMapInterface, pending []route, quota routeQuota) (registration, error) {
	result := registration{overfull: quota.overfull}

	var additions [catalogBuckets][]route
	seen := make(map[route]struct{}, len(pending))
	for _, r := range pending {
		if _, exists := c.routes[r]; exists {
			continue
		}
		if _, duplicate := seen[r]; duplicate {
			continue
		}
		seen[r] = struct{}{}
		if !r.valid() {
			return registration{}, fmt.Errorf("invalid route for Secret %s/%s", r.Namespace, r.Name)
		}
		bucket := r.bucket()
		// If the configured limit was lowered around existing history, retain
		// that history but do not admit any further routes.
		if quota.blocks(bucket, len(additions[bucket])) {
			result.blocked++
			continue
		}
		additions[bucket] = append(additions[bucket], r)
	}
	for bucket, remaining := range additions {
		if len(remaining) == 0 {
			continue
		}
		pages := c.pages[bucket]
		index := len(pages)
		var routes []route
		var cm *corev1.ConfigMap
		if index > 0 && len(pages[index-1].routes) < catalogPageSize {
			index--
			routes = append(routes, pages[index].routes...)
			cm = pages[index].object.DeepCopy()
		}
		for len(remaining) != 0 {
			n := catalogPageSize - len(routes)
			if n > len(remaining) {
				n = len(remaining)
			}
			routes = append(routes, remaining[:n]...)
			data, err := json.Marshal(routes)
			if err != nil {
				return registration{}, fmt.Errorf("encode certificate route catalog routes: %w", err)
			}
			name := shardName(bucket, uint32(index))
			if cm == nil {
				_, err = client.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{catalogLabel: catalogVersion}},
					Data:       map[string]string{catalogDataKey: string(data)},
				}, metav1.CreateOptions{})
			} else {
				cm.Data[catalogDataKey] = string(data)
				_, err = client.Update(ctx, cm, metav1.UpdateOptions{})
			}
			if err != nil {
				return registration{}, fmt.Errorf("append to certificate route catalog shard %q: %w", name, err)
			}
			if result.added == nil {
				result.added = make(map[route]struct{})
			}
			for _, r := range remaining[:n] {
				result.added[r] = struct{}{}
			}
			remaining = remaining[n:]
			index++
			routes, cm = nil, nil
		}
	}
	return result, nil
}
