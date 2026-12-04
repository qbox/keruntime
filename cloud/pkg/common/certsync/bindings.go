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
	"k8s.io/apimachinery/pkg/types"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
)

const (
	bindingVersion = "bindings-v1"
	bindingPrefix  = catalogPrefix + "active-"
	bindingDataKey = "active.json"
)

// A binding is the last admitted route of a Secret UID, never its contents.
// Empty UID means the source has no active route. Retired entries keep their
// slot, so all replicas continue to CAS the same ConfigMap for a source.
type binding struct {
	Route route     `json:"route"`
	UID   types.UID `json:"uid,omitempty"`
}

func (b binding) inactive() binding {
	return binding{Route: route{Namespace: b.Route.Namespace, Name: b.Route.Name}}
}

func (b binding) preserves(state sourceState) bool {
	return b.UID != "" && b.UID == state.uid && b.Route.NodeScoped == state.route.NodeScoped && b.Route.NodeName == state.route.NodeName
}

type bindingPage struct {
	object  *corev1.ConfigMap
	bucket  int
	index   uint32
	entries []binding
}

type bindings struct {
	byName   map[string]bindingPage
	pages    [catalogBuckets][]bindingPage
	bySource map[sourceKey]binding
}

func bindingBucket(key sourceKey) int {
	hash := sha256.Sum256([]byte(key.namespace + "/" + key.name))
	return int(hash[0]) % catalogBuckets
}

func bindingPageName(bucket int, index uint32) string {
	return fmt.Sprintf("%s%02x-%08x", bindingPrefix, bucket, index)
}

func decodeBindingPage(cm *corev1.ConfigMap) (bindingPage, error) {
	var b bindingPage
	if n, _ := fmt.Sscanf(strings.TrimPrefix(cm.Name, bindingPrefix), "%02x-%08x", &b.bucket, &b.index); n != 2 ||
		b.bucket < 0 || b.bucket >= catalogBuckets || cm.Name != bindingPageName(b.bucket, b.index) {
		return b, fmt.Errorf("invalid certificate binding shard name %q", cm.Name)
	}
	raw, ok := cm.Data[bindingDataKey]
	if !ok || len(cm.Data) != 1 || len(cm.BinaryData) != 0 {
		return b, fmt.Errorf("invalid data keys in certificate binding shard %q", cm.Name)
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&b.entries); err != nil || decoder.Decode(new(interface{})) != io.EOF ||
		len(b.entries) == 0 || len(b.entries) > catalogPageSize {
		return b, fmt.Errorf("invalid entries in certificate binding shard %q", cm.Name)
	}
	for _, entry := range b.entries {
		if bindingBucket(entry.Route.source()) != b.bucket ||
			(entry.UID == "" && entry != entry.inactive()) {
			return b, fmt.Errorf("misplaced or invalid entry in certificate binding shard %q", cm.Name)
		}
	}
	object := *cm
	b.object = &object
	return b, nil
}

func (b *bindings) index(bySource map[sourceKey][]route, routes map[route]struct{}, previous *bindings) error {
	b.bySource = make(map[sourceKey]binding)
	for _, page := range b.byName {
		b.pages[page.bucket] = append(b.pages[page.bucket], page)
		for _, entry := range page.entries {
			key := entry.Route.source()
			if _, duplicate := b.bySource[key]; duplicate {
				return fmt.Errorf("duplicate certificate binding for Secret %s/%s", key.namespace, key.name)
			}
			if _, admitted := routes[entry.Route]; len(bySource[key]) == 0 || (entry.UID != "" && !admitted) {
				return fmt.Errorf("certificate binding lacks registered history for Secret %s/%s", key.namespace, key.name)
			}
			b.bySource[key] = entry
		}
	}
	for bucket, pages := range b.pages {
		sort.Slice(pages, func(i, j int) bool { return pages[i].index < pages[j].index })
		for i, page := range pages {
			if page.index != uint32(i) || (i != len(pages)-1 && len(page.entries) != catalogPageSize) {
				return fmt.Errorf("missing or incomplete certificate binding shard in bucket %02x", bucket)
			}
		}
	}
	if previous != nil {
		for key := range previous.bySource {
			if _, exists := b.bySource[key]; !exists {
				return lostCatalogBinding(key)
			}
		}
	}
	return nil
}

func lostCatalogBinding(key sourceKey) error {
	return fmt.Errorf("certificate catalog lost an active-route slot for Secret %s/%s", key.namespace, key.name)
}

// update changes existing slots in place and appends new slots to stable
// pages. Every mutation uses a resource-version check (or a create), so two
// conflicting admissions cannot silently replace each other's binding.
func (b *bindings) update(ctx context.Context, client corev1client.ConfigMapInterface, pending []binding) error {
	var additions [catalogBuckets][]binding
	var updates [catalogBuckets]map[sourceKey]binding
	for _, entry := range pending {
		key := entry.Route.source()
		bucket := bindingBucket(key)
		if _, exists := b.bySource[key]; exists {
			if updates[bucket] == nil {
				updates[bucket] = make(map[sourceKey]binding)
			}
			updates[bucket][key] = entry
		} else {
			additions[bucket] = append(additions[bucket], entry)
		}
	}
	write := func(cm *corev1.ConfigMap, bucket, index int, entries []binding) error {
		data, err := json.Marshal(entries)
		if err != nil {
			return err
		}
		name := bindingPageName(bucket, uint32(index))
		if cm == nil {
			_, err = client.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{catalogLabel: bindingVersion}},
				Data:       map[string]string{bindingDataKey: string(data)},
			}, metav1.CreateOptions{})
		} else {
			cm = cm.DeepCopy()
			cm.Data[bindingDataKey] = string(data)
			_, err = client.Update(ctx, cm, metav1.UpdateOptions{})
		}
		if err != nil {
			return fmt.Errorf("write certificate binding shard %q: %w", name, err)
		}
		return nil
	}
	for bucket, remaining := range additions {
		if len(remaining) == 0 && len(updates[bucket]) == 0 {
			continue
		}
		pages := b.pages[bucket]
		for i, page := range pages {
			var changed []binding
			for j, entry := range page.entries {
				if update, ok := updates[bucket][entry.Route.source()]; ok {
					if changed == nil {
						changed = append([]binding(nil), page.entries...)
					}
					changed[j] = update
				}
			}
			if i == len(pages)-1 && len(remaining) > 0 && len(page.entries) < catalogPageSize {
				if changed == nil {
					changed = append([]binding(nil), page.entries...)
				}
				n := minPageEntries(len(remaining), catalogPageSize-len(changed))
				changed = append(changed, remaining[:n]...)
				remaining = remaining[n:]
			}
			if changed != nil {
				if err := write(page.object, bucket, i, changed); err != nil {
					return err
				}
			}
		}
		for i := len(pages); len(remaining) != 0; i++ {
			n := minPageEntries(len(remaining), catalogPageSize)
			if err := write(nil, bucket, i, remaining[:n]); err != nil {
				return err
			}
			remaining = remaining[n:]
		}
	}
	return nil
}

func minPageEntries(remaining, room int) int {
	if remaining < room {
		return remaining
	}
	return room
}
