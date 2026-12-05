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
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestBindingPagesKeepStableSlotsAndDetectMissingHistory(t *testing.T) {
	ctx := context.Background()
	client := fake.NewSimpleClientset()
	maps := client.CoreV1().ConfigMaps(testCatalogNamespace)
	empty, err := readCatalog(ctx, maps, nil)
	if err != nil {
		t.Fatal(err)
	}
	var entries []binding
	var routes []route
	for i := 0; len(entries) <= catalogPageSize; i++ {
		r := route{Namespace: "certs", Name: fmt.Sprintf("cert-%d", i), AppName: "app", Domain: "domain"}
		if bindingBucket(r.source()) == 0 {
			entries = append(entries, binding{Route: r, UID: "fake-uid"})
			routes = append(routes, r)
		}
	}
	if _, err := empty.register(ctx, maps, routes, routeQuota{}); err != nil {
		t.Fatal(err)
	}
	if err := empty.bindings.update(ctx, maps, entries); err != nil {
		t.Fatal(err)
	}
	before, err := readCatalog(ctx, maps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pages := before.bindings.pages[0]; len(pages) != 2 || len(pages[0].entries) != catalogPageSize || len(pages[1].entries) != 1 {
		t.Fatal("binding slots were not allocated in bounded pages")
	}
	retired := entries[0].inactive()
	if err := before.bindings.update(ctx, maps, []binding{retired}); err != nil {
		t.Fatal(err)
	}
	after, err := readCatalog(ctx, maps, before)
	if err != nil {
		t.Fatal(err)
	}
	if after.bindings.pages[0][0].entries[0] != retired || after.bindings.pages[0][1].entries[0] != entries[len(entries)-1] {
		t.Fatal("retiring a binding moved or changed a slot")
	}
	if err := maps.Delete(ctx, bindingPageName(0, 1), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := readCatalog(ctx, maps, after); err == nil || !strings.Contains(err.Error(), "lost an active-route slot") {
		t.Fatalf("lost checkpoint not detected: %v", err)
	}
}

func TestBindingConflictReconfirmsAgainstAuthority(t *testing.T) {
	ctx := context.Background()
	first := certificate("cert", "app", "first", "uid", "1")
	client := fake.NewSimpleClientset(first)
	c, store := testController(client, first)
	before := refresh(t, c)
	second := certificate("cert", "app", "second", "uid", "2")
	third := certificate("cert", "app", "third", "uid", "3")
	revise(t, client, store, second)
	api := client.CoreV1().ConfigMaps(testCatalogNamespace)
	catalog, err := readCatalog(ctx, api, nil)
	if err != nil {
		t.Fatal(err)
	}
	thirdRoute := stateOf(third).route
	if _, err := catalog.register(ctx, api, []route{thirdRoute}, routeQuota{}); err != nil {
		t.Fatal(err)
	}
	triggered := false
	maps := corev1.SchemeGroupVersion.WithResource("configmaps")
	client.PrependReactor("update", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		proposed := action.(k8stesting.UpdateAction).GetObject().(*corev1.ConfigMap)
		if triggered || proposed.Labels[catalogLabel] != bindingVersion {
			return false, nil, nil
		}
		triggered = true
		current, err := client.Tracker().Get(maps, testCatalogNamespace, proposed.Name)
		if err != nil {
			return true, nil, err
		}
		winner := current.(*corev1.ConfigMap)
		data, err := json.Marshal([]binding{{Route: thirdRoute, UID: third.UID}})
		if err != nil {
			return true, nil, err
		}
		winner.Data[bindingDataKey] = string(data)
		winner.ResourceVersion = "3"
		if err := client.Tracker().Update(maps, winner, testCatalogNamespace); err != nil {
			return true, nil, err
		}
		if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("secrets"), third, third.Namespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewConflict(maps.GroupResource(), proposed.Name, errors.New("another replica admitted the newer route"))
	})
	final := refresh(t, c)
	if !triggered {
		t.Fatal("did not exercise the binding CAS retry")
	}
	want := visit(t, final, "node", before.Revision(), "legacy-delete cert/app/first", "legacy-delete cert/app/second", "update cert/app/third")
	if got := want[len(want)-1].GetResourceVersion(); got != "3" {
		t.Fatalf("binding retry reused stale confirmation at version %s", got)
	}
}
