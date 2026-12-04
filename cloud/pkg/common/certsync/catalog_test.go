package certsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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

func TestCatalogObject(t *testing.T) {
	for _, tt := range []struct {
		name, label string
		want        bool
	}{
		{shardName(0, 0), catalogVersion, true},
		{bindingPageName(0, 0), bindingVersion, true},
		{catalogPrefix + "malformed-shard", catalogVersion, true},
		{shardName(0, 0), "", false},
		{shardName(0, 0), "other", false},
		{"ordinary-config", catalogVersion, false},
	} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: tt.name}}
		if tt.label != "" {
			cm.Labels = map[string]string{catalogLabel: tt.label}
		}
		if got := isCatalogObject(cm); got != tt.want {
			t.Errorf("isCatalogObject(%q, label=%q) = %t, want %t", tt.name, tt.label, got, tt.want)
		}
	}
	if isCatalogObject(nil) {
		t.Error("nil ConfigMap marked as catalog")
	}
}

func TestCatalogOnlyDecodesChangedShardsAndRejectsLoss(t *testing.T) {
	base := stateOf(certificate("cert", "app", "domain", "u", "1")).route
	other := base
	for i := 0; other.bucket() == base.bucket(); i++ {
		other.Domain = fmt.Sprintf("other-%d", i)
	}
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	configMaps := client.CoreV1().ConfigMaps(testCatalogNamespace)
	empty, err := readCatalog(ctx, configMaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := empty.register(ctx, configMaps, []route{base, other}, routeQuota{}); err != nil {
		t.Fatal(err)
	}
	for i, r := range []route{base, other} {
		object, err := configMaps.Get(ctx, shardName(r.bucket(), 0), metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		object.UID = types.UID(fmt.Sprintf("uid-%d", i))
		object.ResourceVersion = "1"
		if _, err := configMaps.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := readCatalog(ctx, configMaps, empty)
	if err != nil {
		t.Fatal(err)
	}
	stable, err := readCatalog(ctx, configMaps, first)
	if err != nil || stable != first {
		t.Fatalf("unchanged namespace list must reuse the validated catalog: %v", err)
	}

	name := shardName(other.bucket(), 0)
	object := first.byName[name].object.DeepCopy()
	object.ResourceVersion = "2"
	added := moreRoutes(other, 1)[0]
	data, err := json.Marshal([]route{other, added})
	if err != nil {
		t.Fatal(err)
	}
	object.Data[catalogDataKey] = string(data)
	if _, err := configMaps.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	updated, err := readCatalog(ctx, configMaps, first)
	if err != nil {
		t.Fatal(err)
	}
	stableName := shardName(base.bucket(), 0)
	if len(updated.routes) != 3 || updated.byName[stableName].object != first.byName[stableName].object {
		t.Fatal("changed catalog must decode the updated shard and reuse the unchanged shard")
	}
	object.Data[catalogDataKey] = "not-json"
	// A recreated object, or one with no version, cannot reuse the cached page.
	for _, tt := range []struct{ uid, version string }{{"replacement", "2"}, {"uid-1", ""}, {"uid-1", "3"}} {
		object.UID, object.ResourceVersion = types.UID(tt.uid), tt.version
		if _, err := configMaps.Update(ctx, object, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := readCatalog(ctx, configMaps, updated); err == nil || !strings.Contains(err.Error(), "invalid routes") {
			t.Fatalf("invalid shard with UID %q RV %q not detected: %v", tt.uid, tt.version, err)
		}
	}
	if err := configMaps.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := readCatalog(ctx, configMaps, updated); err == nil || !strings.Contains(err.Error(), "lost a registered route") {
		t.Fatalf("missing tail shard not detected against loaded history: %v", err)
	}
}

func TestCatalogShardingAndNoDuplicateRoutes(t *testing.T) {
	base := stateOf(certificate("cert", "app", "domain", "u1", "1")).route
	routes := moreRoutes(base, catalogPageSize+1)
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	configMaps := client.CoreV1().ConfigMaps(testCatalogNamespace)
	cat, err := readCatalog(ctx, configMaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cat.register(ctx, configMaps, append(routes, routes[0]), routeQuota{}); err != nil {
		t.Fatal(err)
	}
	persisted, err := readCatalog(ctx, configMaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	pages := persisted.pages[base.bucket()]
	if len(persisted.routes) != len(routes) || len(pages) != 2 || len(pages[0].routes) != catalogPageSize || len(pages[1].routes) != 1 {
		t.Fatal("routes not sharded or deduplicated as expected")
	}
	firstPage := pages[0].object.Data[catalogDataKey]
	if _, err := persisted.register(ctx, configMaps, []route{base}, routeQuota{}); err != nil {
		t.Fatal(err)
	}
	persisted, err = readCatalog(ctx, configMaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pages := persisted.pages[base.bucket()]; len(pages[1].routes) != 2 || pages[0].object.Data[catalogDataKey] != firstPage {
		t.Fatal("full pages must not be updated")
	}
}

func TestCatalogCASPreservesOtherWriter(t *testing.T) {
	t.Run("preserve competing history", func(t *testing.T) { testCatalogCAS(t, false, false) })
	t.Run("confirm newer live source", func(t *testing.T) { testCatalogCAS(t, true, false) })
	t.Run("enforce bucket quota after retry", func(t *testing.T) { testCatalogCAS(t, false, true) })
}

func testCatalogCAS(t *testing.T, sourceChanged, quota bool) {
	t.Helper()
	first := certificate("cert", "app", "first", "u1", "1")
	base := stateOf(first).route
	other := moreRoutes(base, 2)
	current := certificate("cert", "app", other[0].Domain, "u1", "2")
	client := fake.NewSimpleClientset(first)
	var opts []Option
	if quota {
		opts = append(opts, WithRouteLimit(2*catalogBuckets))
	}
	c, store := testControllerWithOptions(client, opts, first)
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
		proposed := action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if proposed.Name != name {
			return false, nil, nil
		}
		calls++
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
		if sourceChanged {
			// The informer stays at current; retry must not delete the new
			// route based on a confirmation made before the competing write.
			newer := certificate("cert", "app", other[1].Domain, "u1", "3")
			if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), newer, newer.Namespace); err != nil {
				return true, nil, err
			}
		}
		return true, nil, apierrors.NewConflict(resource.GroupResource(), name, errors.New("other writer updated shard"))
	})

	wantWrites, wantRoutes := 2, 3
	if quota || sourceChanged {
		wantWrites, wantRoutes = 1, 2
	}
	err = c.refresh(ctx)
	if quota {
		if err == nil || !strings.Contains(err.Error(), "1 new routes blocked") {
			t.Fatalf("competing writer should consume the last slot: %v", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	updated := c.Snapshot()
	if calls != wantWrites {
		t.Fatalf("expected %d writes across retry, got %d", wantWrites, calls)
	}
	catalog, err := readCatalog(ctx, configMaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.routes) != wantRoutes {
		t.Fatalf("expected %d routes after retry, got %d", wantRoutes, len(catalog.routes))
	}
	switch {
	case quota:
		visit(t, updated, "node-a", before.Revision(), "legacy-delete cert/app/"+other[1].Domain)
	case sourceChanged:
		visit(t, updated, "node-a", before.Revision(), "legacy-delete cert/app/first", "update cert/app/"+other[1].Domain)
	default:
		visit(t, updated, "node-a", before.Revision(), "legacy-delete cert/app/first", "legacy-delete cert/app/"+other[1].Domain, "update cert/app/"+other[0].Domain)
	}
}
