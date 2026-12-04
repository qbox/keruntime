package certsync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func TestCatalogMetadataFetchesOnlyChangedShards(t *testing.T) {
	const namespace = "catalog"
	old := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: shardName(0, 0), Namespace: namespace, UID: "stable", ResourceVersion: "10", Labels: map[string]string{catalogLabel: catalogVersion},
	}}
	changed := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{
		Name: shardName(1, 0), Namespace: namespace, UID: "changed", ResourceVersion: "11", Labels: map[string]string{catalogLabel: catalogVersion},
	}}
	previous := &catalog{byName: map[string]catalogPage{old.Name: {object: old}}}
	for _, concurrentChange := range []bool{false, true} {
		t.Run(map[bool]string{false: "reuse", true: "concurrent-change"}[concurrentChange], func(t *testing.T) {
			reads := make(chan string, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const path = "/api/v1/namespaces/" + namespace + "/configmaps"
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case path:
					if r.Header.Get("Accept") != "application/json;as=PartialObjectMetadataList;g=meta.k8s.io;v=v1" || r.URL.Query().Get("limit") != "32" || r.URL.Query().Get("resourceVersion") != "" {
						t.Error("expected bounded, most-recent metadata list")
					}
					item, next := old, "page-2"
					if r.URL.Query().Get("continue") == "page-2" {
						item, next = changed, ""
					}
					_ = json.NewEncoder(w).Encode(metav1.PartialObjectMetadataList{
						TypeMeta: metav1.TypeMeta{APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList"},
						ListMeta: metav1.ListMeta{ResourceVersion: "12", Continue: next},
						Items:    []metav1.PartialObjectMetadata{{ObjectMeta: item.ObjectMeta}},
					})
				case path + "/" + changed.Name:
					reads <- changed.Name
					body := changed.DeepCopy()
					if concurrentChange {
						body.ResourceVersion = "13"
					}
					_ = json.NewEncoder(w).Encode(body)
				default:
					t.Errorf("unexpected full read: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			core := client.CoreV1()
			pages, err := listCatalogPages(context.Background(), core.ConfigMaps(namespace), previous, core.RESTClient(), namespace)
			if concurrentChange {
				if !apierrors.IsConflict(err) {
					t.Fatalf("changed shard should force a fresh snapshot, got %v", err)
				}
				return
			}
			if err != nil || len(pages) != 2 || pages[0] != old || pages[1].UID != changed.UID || len(reads) != 1 {
				t.Fatalf("expected one reused shard and one fetched shard, got %d pages, %d GETs, %v", len(pages), len(reads), err)
			}
		})
	}
}
