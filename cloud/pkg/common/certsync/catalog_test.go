package certsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func moreRoutes(base route, n int) []route {
	var routes []route
	for i := 0; len(routes) < n; i++ {
		r := base
		r.Domain = fmt.Sprintf("history-%04d", i)
		if r.bucket() == base.bucket() && r != base {
			routes = append(routes, r)
		}
	}
	return routes
}

func TestCatalogShardingAndNoDuplicateRoutes(t *testing.T) {
	base := stateOf(certificate("cert", "app", "domain", "u1", "1")).route
	routes := moreRoutes(base, catalogPageSize+1)
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	configMaps := client.CoreV1().ConfigMaps(testCatalogNamespace)
	cat, err := readCatalog(ctx, configMaps)
	if err != nil {
		t.Fatal(err)
	}
	if err := cat.register(ctx, append(routes, routes[0])); err != nil {
		t.Fatal(err)
	}
	persisted, err := readCatalog(ctx, configMaps)
	if err != nil {
		t.Fatal(err)
	}
	pages := persisted.pages[base.bucket()]
	if len(persisted.routes) != len(routes) || len(pages) != 2 || len(pages[0].routes) != catalogPageSize || len(pages[1].routes) != 1 {
		t.Fatal("routes not sharded or deduplicated as expected")
	}
	firstPage := pages[0].object.Data[catalogDataKey]
	if err := persisted.register(ctx, []route{base}); err != nil {
		t.Fatal(err)
	}
	persisted, err = readCatalog(ctx, configMaps)
	if err != nil {
		t.Fatal(err)
	}
	if pages := persisted.pages[base.bucket()]; len(pages[1].routes) != 2 || pages[0].object.Data[catalogDataKey] != firstPage {
		t.Fatal("full pages must not be updated")
	}
}

func TestCatalogCASPreservesOtherWriter(t *testing.T) {
	first := certificate("cert", "app", "first", "u1", "1")
	base := stateOf(first).route
	other := moreRoutes(base, 2)
	current := certificate("cert", "app", other[0].Domain, "u1", "2")
	client := fake.NewSimpleClientset(first)
	c, store := testController(client, first)
	before := refresh(t, c)
	revise(t, client, store, current)

	resource := corev1.SchemeGroupVersion.WithResource("configmaps")
	configMaps := client.CoreV1().ConfigMaps(testCatalogNamespace)
	name := shardName(base.bucket(), 0)
	ctx := context.Background()
	cm, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cm.ResourceVersion = "100"
	if _, err := configMaps.Update(ctx, cm, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	client.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		proposed := action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if calls > 1 {
			if proposed.ResourceVersion != "101" {
				t.Errorf("retry used stale resourceVersion %q", proposed.ResourceVersion)
			}
			return false, nil, nil
		}
		if proposed.ResourceVersion != "100" {
			t.Errorf("update did not CAS at the read resourceVersion: %q", proposed.ResourceVersion)
		}
		obj, err := client.Tracker().Get(resource, testCatalogNamespace, name)
		if err != nil {
			return true, nil, err
		}
		competing := obj.(*corev1.ConfigMap)
		data, err := json.Marshal([]route{base, other[1]})
		if err != nil {
			return true, nil, err
		}
		competing.ResourceVersion = "101"
		competing.Data[catalogDataKey] = string(data)
		if err := client.Tracker().Update(resource, competing, testCatalogNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(resource.GroupResource(), name, errors.New("other writer updated shard"))
	})

	updated := refresh(t, c)
	if calls != 2 {
		t.Fatalf("expected a conflict and retry, got %d writes", calls)
	}
	catalog, err := readCatalog(ctx, configMaps)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.routes) != 3 {
		t.Fatalf("lost routes while retrying conflict: %d entries", len(catalog.routes))
	}
	visit(t, updated, "node-a", before.Revision(), "delete cert/app/first", "delete cert/app/"+other[1].Domain, "update cert/app/"+other[0].Domain)
}
