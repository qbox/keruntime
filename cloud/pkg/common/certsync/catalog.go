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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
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

// CatalogName reports whether a ConfigMap name is reserved for the CloudCore
// route catalog. These ConfigMaps must never be distributed to the edge.
func CatalogName(name string) bool {
	return strings.HasPrefix(name, catalogPrefix)
}

type sourceKey struct {
	namespace, name string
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
	index  uint32
	routes []route
}

type catalog struct {
	client corev1client.ConfigMapInterface
	pages  [catalogBuckets][]catalogPage
	routes map[route]struct{}
}

func shardName(bucket int, page uint32) string {
	return fmt.Sprintf("%s%02x-%08x", catalogPrefix, bucket, page)
}

func readCatalog(ctx context.Context, client corev1client.ConfigMapInterface) (*catalog, error) {
	// Leave ResourceVersion unset so the list is a most-recent read. A list
	// served from an arbitrarily stale cache could hide another writer's route.
	list, err := client.List(ctx, metav1.ListOptions{LabelSelector: catalogLabel + "=" + catalogVersion})
	if err != nil {
		return nil, fmt.Errorf("list certificate route catalog: %w", err)
	}
	c := &catalog{client: client, routes: make(map[route]struct{})}
	for i := range list.Items {
		cm := &list.Items[i]
		if !CatalogName(cm.Name) {
			continue
		}
		var bucket int
		var index uint32
		if n, _ := fmt.Sscanf(strings.TrimPrefix(cm.Name, catalogPrefix), "%02x-%08x", &bucket, &index); n != 2 ||
			bucket < 0 || bucket >= catalogBuckets || cm.Name != shardName(bucket, index) {
			return nil, fmt.Errorf("invalid certificate route catalog shard name %q", cm.Name)
		}
		raw, ok := cm.Data[catalogDataKey]
		if !ok || len(cm.Data) != 1 || len(cm.BinaryData) != 0 {
			return nil, fmt.Errorf("invalid data keys in certificate route catalog shard %q", cm.Name)
		}
		var routes []route
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&routes); err != nil || decoder.Decode(new(interface{})) != io.EOF ||
			len(routes) == 0 || len(routes) > catalogPageSize {
			return nil, fmt.Errorf("invalid routes in certificate route catalog shard %q", cm.Name)
		}
		for _, r := range routes {
			if !r.valid() || r.bucket() != bucket {
				return nil, fmt.Errorf("misplaced or invalid route in certificate route catalog shard %q", cm.Name)
			}
			if _, exists := c.routes[r]; exists {
				return nil, fmt.Errorf("duplicate route in certificate route catalog shard %q", cm.Name)
			}
			c.routes[r] = struct{}{}
		}
		c.pages[bucket] = append(c.pages[bucket], catalogPage{object: cm, index: index, routes: routes})
	}
	for bucket, pages := range c.pages {
		sort.Slice(pages, func(i, j int) bool { return pages[i].index < pages[j].index })
		for i, page := range pages {
			if page.index != uint32(i) || (i != len(pages)-1 && len(page.routes) != catalogPageSize) {
				return nil, fmt.Errorf("missing or incomplete certificate route catalog shard in bucket %02x", bucket)
			}
		}
	}
	return c, nil
}

// register appends routes in bounded batches. Existing pages are updated with
// the resourceVersion read by readCatalog (CAS). Full pages never change. If
// another writer wins an update or create, the caller reloads the whole catalog
// and retries, so it sees any routes added by that writer before publishing.
func (c *catalog) register(ctx context.Context, pending []route) error {
	var additions [catalogBuckets][]route
	seen := make(map[route]struct{}, len(pending))
	for _, r := range pending {
		if !r.valid() {
			return fmt.Errorf("invalid route for Secret %s/%s", r.Namespace, r.Name)
		}
		if _, exists := c.routes[r]; exists {
			continue
		}
		if _, duplicate := seen[r]; duplicate {
			continue
		}
		seen[r] = struct{}{}
		bucket := r.bucket()
		additions[bucket] = append(additions[bucket], r)
	}
	for bucket, remaining := range additions {
		pages := c.pages[bucket]
		for len(remaining) != 0 {
			index := len(pages)
			var routes []route
			var cm *corev1.ConfigMap
			if index > 0 && len(pages[index-1].routes) < catalogPageSize {
				index--
				routes = append(routes, pages[index].routes...)
				cm = pages[index].object.DeepCopy()
			}
			n := catalogPageSize - len(routes)
			if n > len(remaining) {
				n = len(remaining)
			}
			routes = append(routes, remaining[:n]...)
			data, err := json.Marshal(routes)
			if err != nil {
				return fmt.Errorf("encode certificate route catalog routes: %w", err)
			}
			name := shardName(bucket, uint32(index))
			if cm == nil {
				cm, err = c.client.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{catalogLabel: catalogVersion}},
					Data:       map[string]string{catalogDataKey: string(data)},
				}, metav1.CreateOptions{})
			} else {
				cm.Data[catalogDataKey] = string(data)
				cm, err = c.client.Update(ctx, cm, metav1.UpdateOptions{})
			}
			if err != nil {
				return fmt.Errorf("append to certificate route catalog shard %q: %w", name, err)
			}
			page := catalogPage{object: cm, index: uint32(index), routes: routes}
			if index == len(pages) {
				pages = append(pages, page)
			} else {
				pages[index] = page
			}
			for _, r := range remaining[:n] {
				c.routes[r] = struct{}{}
			}
			remaining = remaining[n:]
		}
		c.pages[bucket] = pages
	}
	return nil
}
