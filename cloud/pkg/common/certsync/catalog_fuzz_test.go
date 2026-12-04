//go:build go1.18
// +build go1.18

package certsync

import (
	"encoding/json"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func FuzzCatalogShard(f *testing.F) {
	a := route{Namespace: "apps", Name: "cert", AppName: "example", Domain: "example.com"}
	routeJSON, _ := json.Marshal([]route{a})
	bindingJSON, _ := json.Marshal([]binding{{Route: a, UID: "fixture"}})
	f.Add(false, shardName(a.bucket(), 0), routeJSON)
	f.Add(true, bindingPageName(bindingBucket(a.source()), 0), bindingJSON)
	f.Add(false, "malformed", []byte("[]"))

	f.Fuzz(func(t *testing.T, active bool, name string, raw []byte) {
		if len(raw) > 1<<20 || len(name) > 253 {
			return
		}
		dataKey, label := catalogDataKey, catalogVersion
		if active {
			dataKey, label = bindingDataKey, bindingVersion
		}
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{catalogLabel: label}},
			Data:       map[string]string{dataKey: string(raw)},
		}
		if active {
			page, err := decodeBindingPage(cm)
			if err != nil {
				return
			}
			data, err := json.Marshal(page.entries)
			if err != nil {
				t.Fatal(err)
			}
			cm.Data[dataKey] = string(data)
			next, err := decodeBindingPage(cm)
			if err != nil || !reflect.DeepEqual(page.entries, next.entries) {
				t.Fatal("accepted active bindings did not survive a round trip")
			}
			return
		}
		page, err := decodeCatalogPage(cm)
		if err != nil {
			return
		}
		data, err := json.Marshal(page.routes)
		if err != nil {
			t.Fatal(err)
		}
		cm.Data[dataKey] = string(data)
		next, err := decodeCatalogPage(cm)
		if err != nil || !reflect.DeepEqual(page.routes, next.routes) {
			t.Fatal("accepted routes did not survive a round trip")
		}
	})
}
