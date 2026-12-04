package certsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

const testCatalogNamespace = "cloud-system"

func certificate(name, app, domain, uid, version string, scope ...string) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       "certificates",
			Name:            name,
			UID:             types.UID(uid),
			ResourceVersion: version,
			Labels:          map[string]string{constants.ConfigType: constants.Native, constants.AppName: app, constants.Domain: domain},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       []byte("test-cert-" + version),
			corev1.TLSPrivateKeyKey: []byte("test-private-key-" + version),
		},
	}
	if len(scope) != 0 {
		secret.Labels[constants.NodeName] = scope[0]
	}
	return secret
}

func TestManagedAndReservedPrefix(t *testing.T) {
	for _, secret := range []*corev1.Secret{
		certificate("cert", "app", "domain", "u", "1"),
		certificate("cert", "app", "domain", "u", "1", "node-a"),
		certificate("cert", "app", "domain", "u", "1", ""),
	} {
		if !Managed(secret) {
			t.Errorf("native certificate with labels %v not recognized", secret.Labels)
		}
	}
	podSecret := certificate("cert", "app", "domain", "u", "1")
	podSecret.Labels[constants.ConfigType] = constants.Pod
	for _, secret := range []*corev1.Secret{
		nil,
		{},
		podSecret,
		certificate("cert", "", "domain", "u", "1"),
		certificate("cert", "app", "", "u", "1"),
	} {
		if Managed(secret) {
			t.Error("unmanaged Secret recognized as certificate")
		}
	}
	if !CatalogName(shardName(0, 0)) || !CatalogName(catalogPrefix+"future-version") || CatalogName("ordinary-config") {
		t.Error("incorrect catalog name reservation")
	}
}

func testController(client *fake.Clientset, initial ...*corev1.Secret) (*Controller, cache.Store) {
	return testControllerWithOptions(client, nil, initial...)
}

func testControllerWithOptions(client *fake.Clientset, opts []Option, initial ...*corev1.Secret) (*Controller, cache.Store) {
	informer := informers.NewSharedInformerFactory(client, 0).Core().V1().Secrets()
	c := New(testCatalogNamespace, client, informer, opts...)
	store := informer.Informer().GetStore()
	for _, s := range initial {
		if err := store.Add(s.DeepCopy()); err != nil {
			panic(err)
		}
	}
	return c, store
}

func refresh(t *testing.T, c *Controller) *Snapshot {
	t.Helper()
	if err := c.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := c.Snapshot()
	if s == nil || s.Revision() == 0 {
		t.Fatal("no published snapshot")
	}
	return s
}

func revise(t *testing.T, client *fake.Clientset, store cache.Store, s *corev1.Secret) {
	t.Helper()
	if _, err := client.CoreV1().Secrets(s.Namespace).Update(context.Background(), s, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(s.DeepCopy()); err != nil {
		t.Fatal(err)
	}
}

// visitMutableSecrets is a test adapter over the production transport path.
// Decode update bodies to verify them without relying on shared mutable data.
func visitMutableSecrets(s *Snapshot, node string, since uint64, send func(*beehivemodel.Message) error) error {
	return s.VisitNodeSources(node, since, s.Revision(), SourceID{}, func(id SourceID) error {
		return s.DeliverNodeSource(node, id, true, func(msg *beehivemodel.Message) error {
			if msg.GetOperation() == beehivemodel.UpdateOperation {
				body, err := msg.GetContentData()
				if err != nil {
					return err
				}
				var secret corev1.Secret
				if err := json.Unmarshal(body, &secret); err != nil {
					return err
				}
				msg.FillBody(&secret)
			}
			return send(msg)
		})
	})
}

func visit(t *testing.T, s *Snapshot, node string, since uint64, want ...string) []*beehivemodel.Message {
	t.Helper()
	var messages []*beehivemodel.Message
	var got []string
	err := visitMutableSecrets(s, node, since, func(m *beehivemodel.Message) error {
		messages = append(messages, m)
		if m.GetSource() != modules.EdgeControllerModuleName || m.GetGroup() != constants.GroupResource {
			t.Errorf("unexpected route: %v", m.Router)
		}
		secret, ok := m.GetContent().(*corev1.Secret)
		if !ok || secret.Name == "" || secret.Namespace != "certificates" {
			t.Fatalf("invalid v1 Secret body in %s", m.GetResource())
		}
		op := m.GetOperation()
		if op == beehivemodel.DeleteOperation && secret.TypeMeta == (metav1.TypeMeta{}) {
			op = "legacy-" + op
		} else if secret.TypeMeta != secretTypeMeta() {
			t.Fatalf("invalid v1 Secret wire kind in %s", m.GetResource())
		}
		got = append(got, op+" "+strings.TrimPrefix(m.GetResource(), "node/"+node+"/certificates/secret/"))
		if m.GetOperation() == beehivemodel.DeleteOperation {
			if want := (metav1.ObjectMeta{Name: secret.Name, Namespace: secret.Namespace}); !reflect.DeepEqual(secret.ObjectMeta, want) ||
				secret.Data != nil || secret.StringData != nil || secret.Type != "" || m.GetResourceVersion() != "" {
				t.Errorf("tombstone contains more than minimal Secret identity: %s", m.GetResource())
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Visit(%q, %d) = %v, want %v", node, since, got, want)
	}
	return messages
}

func TestRotationAndImmutableLatestRevision(t *testing.T) {
	original := certificate("cert-a", "app", "domain", "u1", "101")
	unchanged := certificate("cert-b", "app", "other", "u2", "102")
	client := fake.NewSimpleClientset(original, unchanged)
	c, store := testController(client, original, unchanged)
	if c.Snapshot() != nil {
		t.Fatal("snapshot must be nil on startup")
	}
	first := refresh(t, c)
	messages := visit(t, first, "node-a", 0, "update cert-a/app/domain", "update cert-b/app/other")
	modified := messages[0].GetContent().(*corev1.Secret)
	modified.Data[corev1.TLSPrivateKeyKey][0] = '!'
	modified.Labels[constants.AppName] = "callback-mutated"

	second := original.DeepCopy()
	second.ResourceVersion = "103"
	second.Data[corev1.TLSPrivateKeyKey] = []byte("rotated")
	revise(t, client, store, second)
	third := second.DeepCopy()
	third.ResourceVersion = "104"
	third.Data[corev1.TLSPrivateKeyKey] = []byte("latest")
	mid := refresh(t, c)
	revise(t, client, store, third)
	client.ClearActions()
	latest := refresh(t, c)
	if !(first.Revision() < mid.Revision() && mid.Revision() < latest.Revision()) {
		t.Fatalf("non-increasing revisions: %d, %d, %d", first.Revision(), mid.Revision(), latest.Revision())
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "configmaps" && action.GetVerb() != "list" {
			t.Errorf("rotation must not rewrite route state, saw %s", action.GetVerb())
		}
	}
	messages = visit(t, latest, "node-a", first.Revision(), "update cert-a/app/domain")
	if messages[0].GetResourceVersion() != "104" || string(messages[0].GetContent().(*corev1.Secret).Data[corev1.TLSPrivateKeyKey]) != "latest" {
		t.Fatal("latest revision did not coalesce rotations")
	}
	messages = visit(t, first, "node-a", 0, "update cert-a/app/domain", "update cert-b/app/other")
	stillOriginal := messages[0].GetContent().(*corev1.Secret)
	if string(stillOriginal.Data[corev1.TLSPrivateKeyKey]) != "test-private-key-101" || stillOriginal.Labels[constants.AppName] != "app" {
		t.Fatal("previous snapshot was changed by rotation or callback")
	}
	visit(t, latest, "node-a", latest.Revision())
}

func TestDeletionAfterRestartAndDurableMetadataOnly(t *testing.T) {
	broadcast := certificate("broadcast", "app", "example", "u1", "10")
	directed := certificate("directed", "app", "example", "u2", "20", "node-a")
	client := fake.NewSimpleClientset(broadcast, directed)
	c, _ := testController(client, broadcast, directed)
	first := refresh(t, c)
	visit(t, first, "node-a", 0, "update broadcast/app/example", "update directed/app/example")
	visit(t, first, "node-b", 0, "update broadcast/app/example")

	ctx := context.Background()
	catalogObjects, err := client.CoreV1().ConfigMaps(testCatalogNamespace).List(ctx, metav1.ListOptions{})
	if err != nil || len(catalogObjects.Items) == 0 {
		t.Fatalf("could not read catalog: %v", err)
	}
	for _, cm := range catalogObjects.Items {
		if !CatalogName(cm.Name) || cm.Namespace != testCatalogNamespace || len(cm.Data) != 1 || len(cm.BinaryData) != 0 {
			t.Fatal("invalid catalog schema or namespace")
		}
		switch cm.Labels[catalogLabel] {
		case catalogVersion:
			if _, err := decodeCatalogPage(&cm); err != nil {
				t.Fatal(err)
			}
		case bindingVersion:
			if _, err := decodeBindingPage(&cm); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("unexpected persisted catalog kind")
		}
		for _, data := range cm.Data {
			if strings.Contains(data, "test-private-key") || strings.Contains(data, "test-cert") {
				t.Fatal("certificate material persisted")
			}
		}
	}

	for _, s := range []*corev1.Secret{broadcast, directed} {
		if err := client.CoreV1().Secrets(s.Namespace).Delete(ctx, s.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	// Neither deletion is delivered to the original CloudCore.
	restarted, _ := testController(client)
	s := refresh(t, restarted)
	visit(t, s, "node-a", 0, "delete broadcast/app/example", "delete directed/app/example")
	visit(t, s, "node-b", 0, "delete broadcast/app/example")
	client.ClearActions()
	if unchanged := refresh(t, restarted); unchanged != s {
		t.Fatal("stable deletion history changed the plan")
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "secrets" && action.GetVerb() == "get" {
			t.Error("stable historical absence must not be GET-checked on every poll")
		}
	}
}

func TestScopeAndSameNameReassignment(t *testing.T) {
	initial := certificate("cert", "app", "old", "original", "201")
	client := fake.NewSimpleClientset(initial)
	c, store := testController(client, initial)
	first := refresh(t, c)

	// Narrowing scope alone does not delete the still-allowed exact key.
	revise(t, client, store, certificate("cert", "app", "old", "original", "202", "node-a"))
	directed := refresh(t, c)
	visit(t, directed, "node-a", first.Revision(), "update cert/app/old")
	visit(t, directed, "node-b", first.Revision(), "delete cert/app/old")

	// Replace the Secret with a new UID and suffix at the same physical name.
	ctx := context.Background()
	secrets := client.CoreV1().Secrets(initial.Namespace)
	if err := secrets.Delete(ctx, initial.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	recreated := certificate("cert", "app", "new", "replacement", "203", "node-a")
	if _, err := secrets.Create(ctx, recreated, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(recreated.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	reassigned := refresh(t, c)
	messages := visit(t, reassigned, "node-a", 0, "legacy-delete cert/app/old", "update cert/app/new")
	if messages[1].GetContent().(*corev1.Secret).UID != recreated.UID {
		t.Fatal("replacement UID not delivered")
	}
	visit(t, reassigned, "node-b", directed.Revision(), "delete cert/app/old")

	// Explicit empty is not broadcast; moving the same suffix to node-b
	// later removes it from node-a while keeping node-b's exact key live.
	revise(t, client, store, certificate("cert", "app", "new", "replacement", "204", ""))
	empty := refresh(t, c)
	visit(t, empty, "node-a", reassigned.Revision(), "delete cert/app/new", "delete cert/app/old")
	visit(t, empty, "node-b", 0, "delete cert/app/old")
	revise(t, client, store, certificate("cert", "app", "new", "replacement", "205", "node-b"))
	moved := refresh(t, c)
	visit(t, moved, "node-a", empty.Revision(), "delete cert/app/new", "delete cert/app/old")
	visit(t, moved, "node-b", 0, "legacy-delete cert/app/old", "update cert/app/new")

	stop := errors.New("stop visit")
	calls := 0
	err := visitMutableSecrets(moved, "node-b", 0, func(*beehivemodel.Message) error { calls++; return stop })
	if err != stop || calls != 1 {
		t.Fatalf("Visit did not stop on first send error (err=%v, calls=%d)", err, calls)
	}
	visit(t, moved, "node-b", 0, "legacy-delete cert/app/old", "update cert/app/new")
}

func TestStartupListsEachSourceNamespaceOnceAcrossCASRetry(t *testing.T) {
	var secrets []*corev1.Secret
	var objects []runtime.Object
	for _, namespace := range []string{"certificates", "other-certs"} {
		for i := 0; i < 32; i++ {
			secret := certificate(fmt.Sprintf("cert-%02d", i), "app", "domain", fmt.Sprint(i), "1")
			secret.Namespace = namespace
			secrets = append(secrets, secret)
			objects = append(objects, secret)
		}
	}
	client := fake.NewSimpleClientset(objects...)
	c, _ := testController(client, secrets...)
	if !c.indexed {
		t.Fatal("expected managed Secret index on an unused informer")
	}
	conflict := false
	client.PrependReactor("create", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if conflict {
			return false, nil, nil
		}
		conflict = true
		competing := action.(k8stesting.CreateAction).GetObject().(*corev1.ConfigMap).DeepCopy()
		var routes []route
		if err := json.Unmarshal([]byte(competing.Data[catalogDataKey]), &routes); err != nil {
			return true, nil, err
		}
		data, err := json.Marshal(routes[:1])
		if err != nil {
			return true, nil, err
		}
		competing.Data[catalogDataKey] = string(data)
		if err := client.Tracker().Create(action.GetResource(), competing, testCatalogNamespace); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewAlreadyExists(action.GetResource().GroupResource(), competing.Name)
	})
	first := refresh(t, c)
	if !conflict || len(first.plans) != len(secrets) {
		t.Fatalf("expected successful retry with %d live sources, got %d", len(secrets), len(first.plans))
	}
	reads := map[string]int{}
	for _, action := range client.Actions() {
		if action.GetResource().Resource != "secrets" {
			continue
		}
		if action.GetVerb() != "list" || action.(k8stesting.ListAction).GetListRestrictions().Labels.String() != nativeSecrets {
			t.Fatalf("startup used %s instead of a native-filtered namespace list", action.GetVerb())
		}
		reads[action.GetNamespace()]++
	}
	if want := map[string]int{"certificates": 1, "other-certs": 1}; !reflect.DeepEqual(reads, want) {
		t.Fatalf("namespace reads across CAS retry = %v, want %v", reads, want)
	}
	client.ClearActions()
	if unchanged := refresh(t, c); unchanged != first {
		t.Fatal("unchanged input was republished")
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "secrets" {
			t.Errorf("stable plan should not do an authoritative Secret %s", action.GetVerb())
		}
	}
}

func TestStartupPagedReadDistinguishesUnmanagedReplacement(t *testing.T) {
	absent := certificate("absent", "app", "domain", "u1", "1")
	managed := certificate("replaced", "app", "domain", "u2", "1")
	malformed := certificate("malformed", "app", "domain", "u3", "1")
	client := fake.NewSimpleClientset(absent, managed, malformed)
	writer, store := testController(client, absent, managed, malformed)
	refresh(t, writer)
	secrets := client.CoreV1().Secrets(managed.Namespace)
	for _, name := range []string{absent.Name, managed.Name} {
		if err := secrets.Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	replacement := managed.DeepCopy()
	replacement.UID = "new-uid"
	replacement.Labels = nil
	if _, err := secrets.Create(context.Background(), replacement, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	malformed = malformed.DeepCopy()
	malformed.ResourceVersion = "2"
	delete(malformed.Labels, constants.Domain)
	revise(t, client, store, malformed)
	client.ClearActions()
	pages := 0
	client.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pages++
		if action.GetNamespace() != managed.Namespace || action.(k8stesting.ListAction).GetListRestrictions().Labels.String() != nativeSecrets {
			t.Error("authoritative source List must be native-filtered in the source namespace")
		}
		if pages == 1 {
			return true, &corev1.SecretList{ListMeta: metav1.ListMeta{Continue: "next-page"}}, nil
		}
		return true, &corev1.SecretList{Items: []corev1.Secret{*malformed}}, nil
	})
	reader, _ := testController(client) // Its watch has no historical keys.
	visit(t, refresh(t, reader), "node-a", 0, "delete absent/app/domain", "legacy-delete malformed/app/domain", "legacy-delete replaced/app/domain")
	if pages != 2 {
		t.Fatalf("expected two authoritative native pages; got %d", pages)
	}
	gets := make(map[string]int)
	for _, action := range client.Actions() {
		if action.Matches("get", "secrets") {
			gets[action.(k8stesting.GetAction).GetName()]++
		}
	}
	if want := map[string]int{absent.Name: 1, managed.Name: 1}; !reflect.DeepEqual(gets, want) {
		t.Errorf("historic misses used GETs %v, want %v", gets, want)
	}
}

func TestAuthoritativeReadPreventsStaleCacheDeletion(t *testing.T) {
	old := certificate("cert", "app", "old", "u1", "1", "node-a")
	client := fake.NewSimpleClientset(old)
	writer, writerStore := testController(client, old)
	refresh(t, writer)
	reader, readerStore := testController(client) // cache is missing the existing source
	visit(t, refresh(t, reader), "node-a", 0, "update cert/app/old")
	if err := readerStore.Add(old.DeepCopy()); err != nil {
		t.Fatal(err)
	}

	newer := certificate("cert", "app", "newer", "u1", "2", "node-b")
	revise(t, client, writerStore, newer)
	refresh(t, writer)
	// Reader sees the new route in the catalog but a stale object in its
	// informer. Its plan must use the current scope and not delete node-b.
	actual := refresh(t, reader)
	visit(t, actual, "node-a", 0, "delete cert/app/old")
	visit(t, actual, "node-b", 0, "update cert/app/newer")

	// Label removal is semantically a deletion, including while the local
	// watch still shows a different managed version.
	unmanaged := newer.DeepCopy()
	unmanaged.ResourceVersion = "3"
	delete(unmanaged.Labels, constants.Domain)
	revise(t, client, writerStore, unmanaged)
	deleted := refresh(t, reader)
	visit(t, deleted, "node-b", actual.Revision(), "legacy-delete cert/app/newer")
}

func TestUnmanagedReplacementPreservesGenericMetaV2Row(t *testing.T) {
	original := certificate("cert", "app", "old", "original", "1")
	client := fake.NewSimpleClientset(original)
	c, store := testController(client, original)
	before := refresh(t, c)
	ctx := context.Background()
	secrets := client.CoreV1().Secrets(original.Namespace)
	if err := secrets.Delete(ctx, original.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	replacement := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: original.Namespace, Name: original.Name, UID: "replacement", ResourceVersion: "2",
	}}
	if _, err := secrets.Create(ctx, replacement, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Update(replacement); err != nil {
		t.Fatal(err)
	}
	after := refresh(t, c)
	messages := visit(t, after, "node-a", before.Revision(), "legacy-delete cert/app/old")
	data, err := messages[0].GetContentData()
	if err != nil {
		t.Fatal(err)
	}
	// This is the same codec used by the Edge meta_v2 message imitator.
	if err := runtime.DecodeInto(unstructured.UnstructuredJSONScheme, data, &unstructured.Unstructured{}); !runtime.IsMissingKind(err) {
		t.Fatalf("legacy-only delete could affect the generic ns/name row: %v", err)
	}
	if err := secrets.Delete(ctx, replacement.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(replacement); err != nil {
		t.Fatal(err)
	}
	visit(t, refresh(t, c), "node-a", after.Revision(), "delete cert/app/old")
}

func TestSourceAllowlistRetainsHistoryWithoutReadingOrDeliveringIt(t *testing.T) {
	owned := certificate("owned", "app", "domain", "u1", "1")
	foreign := certificate("foreign", "app", "domain", "u2", "1")
	foreign.Namespace = "foreign-certs"
	client := fake.NewSimpleClientset(owned, foreign)
	legacyConfig, _ := testController(client, owned, foreign)
	refresh(t, legacyConfig)
	client.ClearActions()
	c, _ := testControllerWithOptions(client, []Option{WithSourceNamespaces([]string{owned.Namespace})}, owned, foreign)
	visit(t, refresh(t, c), "node-a", 0, "update owned/app/domain")
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "secrets" && action.GetNamespace() != owned.Namespace {
			t.Errorf("read Secret outside the source allowlist: %+v", action)
		}
	}
	if _, retained := c.catalog.routes[stateOf(foreign).route]; !retained {
		t.Fatal("history outside allowlist was not retained")
	}
}

func TestRouteQuotaPreservesRotationsRevocationsAndStatus(t *testing.T) {
	ctx := context.Background()
	active := certificate("active", "app", "domain", "active-uid", "1")
	blocked := certificate("blocked", "app", "domain", "other-uid", "1")
	for i := 0; stateOf(blocked).route.bucket() != stateOf(active).route.bucket(); i++ {
		blocked.Labels[constants.Domain] = fmt.Sprintf("blocked-%d", i)
	}
	client := fake.NewSimpleClientset(active)
	var health []bool
	c, store := testControllerWithOptions(client, []Option{WithRouteLimit(catalogBuckets), WithStatusReporter(func(healthy bool) {
		health = append(health, healthy)
	})}, active)
	first := refresh(t, c)
	if _, err := client.CoreV1().Secrets(blocked.Namespace).Create(ctx, blocked, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(blocked); err != nil {
		t.Fatal(err)
	}
	rotated := active.DeepCopy()
	rotated.ResourceVersion = "2"
	revise(t, client, store, rotated)
	if err := c.refresh(ctx); err == nil || !strings.Contains(err.Error(), "1 new routes blocked") {
		t.Fatalf("quota refresh should report one blocked route: %v", err)
	}
	rotatedPlan := c.Snapshot()
	messages := visit(t, rotatedPlan, "node-a", first.Revision(), "update active/app/domain")
	if messages[0].GetResourceVersion() != "2" {
		t.Fatal("quota prevented an admitted route's rotation")
	}
	if err := client.CoreV1().Secrets(active.Namespace).Delete(ctx, active.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(rotated); err != nil {
		t.Fatal(err)
	}
	client.ClearActions()
	if err := c.refresh(ctx); err == nil || !strings.Contains(err.Error(), "1 new routes blocked") {
		t.Fatalf("expected unchanged quota rejection: %v", err)
	}
	for _, action := range client.Actions() {
		if action.GetResource().Resource == "secrets" {
			name, _ := action.(k8stesting.GetAction)
			if name == nil || name.GetName() == blocked.Name {
				t.Fatalf("unchanged quota rejection re-read the blocked Secret: %v", action)
			}
		}
	}
	visit(t, c.Snapshot(), "node-a", rotatedPlan.Revision(), "delete active/app/domain")
	updatedBlocked := blocked.DeepCopy()
	updatedBlocked.ResourceVersion = "2"
	revise(t, client, store, updatedBlocked)
	client.ClearActions()
	if err := c.refresh(ctx); err == nil {
		t.Fatal("unchanged route should still hit quota")
	}
	if got := c.blocked[sourceKey{namespace: blocked.Namespace, name: blocked.Name}]; got.state.version != "2" || got.live != "" {
		t.Fatalf("expected changed Secret to be reconfirmed and cached without a body, got version %q, has body %t", got.state.version, got.live != "")
	}
	if err := client.CoreV1().Secrets(blocked.Namespace).Delete(ctx, blocked.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(updatedBlocked); err != nil {
		t.Fatal(err)
	}
	refresh(t, c)
	if want := []bool{false, true, false, false, false, true}; !reflect.DeepEqual(health, want) {
		t.Fatalf("health = %v, want %v", health, want)
	}
	if len(c.catalog.routes) != 1 {
		t.Fatalf("blocked route was persisted: %d total catalog routes", len(c.catalog.routes))
	}
}

func TestQuotaCacheReconfirmsBeforeAdmission(t *testing.T) {
	ctx := context.Background()
	active := certificate("active", "app", "domain", "active-uid", "1")
	waiting := certificate("waiting", "app", "domain", "waiting-uid", "1")
	for i := 0; stateOf(waiting).route.bucket() != stateOf(active).route.bucket(); i++ {
		waiting.Labels[constants.Domain] = fmt.Sprintf("waiting-%d", i)
	}
	client := fake.NewSimpleClientset(active)
	c, store := testControllerWithOptions(client, []Option{WithRouteLimit(catalogBuckets)}, active)
	refresh(t, c)
	if _, err := client.CoreV1().Secrets(waiting.Namespace).Create(ctx, waiting, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Add(waiting); err != nil {
		t.Fatal(err)
	}
	if err := c.refresh(ctx); err == nil || !strings.Contains(err.Error(), "1 new routes blocked") {
		t.Fatalf("expected a blocked route, got %v", err)
	}
	// The authority has advanced but the informer has not seen it yet. If
	// there is space again, a negative cache hit must not register stale state.
	current := waiting.DeepCopy()
	current.ResourceVersion = "2"
	current.Labels[constants.Domain] = "replacement"
	if _, err := client.CoreV1().Secrets(current.Namespace).Update(ctx, current, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	c.routeLimit = 2 * catalogBuckets
	previous := c.Snapshot().Revision()
	plan := refresh(t, c)
	messages := visit(t, plan, "node-a", previous, "update waiting/app/replacement")
	if messages[0].GetResourceVersion() != current.ResourceVersion || len(c.blocked) != 0 {
		t.Fatal("quota recovery did not use the current authoritative Secret")
	}
}

func TestQuotaBlockedRelabelPreservesOnlyLastAdmittedKeyAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	original := certificate("cert", "app", "original", "uid", "1")
	next := moreRoutes(stateOf(original).route, 2)
	renamed := certificate("cert", next[0].AppName, next[0].Domain, "uid", "2")
	blocked := certificate("cert", next[1].AppName, next[1].Domain, "uid", "3")
	client := fake.NewSimpleClientset(original)
	limits := []Option{WithRouteLimit(2 * catalogBuckets)}
	writer, store := testControllerWithOptions(client, limits, original)
	refresh(t, writer)
	revise(t, client, store, renamed)
	before := refresh(t, writer)
	revise(t, client, store, blocked)

	assertBlocked := func(ctl *Controller, since uint64) {
		t.Helper()
		if err := ctl.refresh(ctx); err == nil || !strings.Contains(err.Error(), "1 new routes blocked") {
			t.Fatalf("expected quota degradation, got %v", err)
		}
		for _, node := range []string{"edge-a", "edge-b"} {
			visit(t, ctl.Snapshot(), node, since, "legacy-delete cert/app/original")
		}
	}
	assertBlocked(writer, before.Revision())
	fresh, freshStore := testControllerWithOptions(client, limits, blocked)
	assertBlocked(fresh, 0) // Rebuild from the catalog, with no previous snapshot.
	// Raising quota admits the new key and retires both old exact suffixes.
	fresh.routeLimit = 3 * catalogBuckets
	after := refresh(t, fresh)
	visit(t, after, "edge-a", 0, "legacy-delete cert/app/"+renamed.Labels[constants.Domain],
		"legacy-delete cert/app/original", "update cert/app/"+blocked.Labels[constants.Domain])
	// Deleting the source still revokes all matching history.
	if err := client.CoreV1().Secrets(blocked.Namespace).Delete(ctx, blocked.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := freshStore.Delete(blocked); err != nil {
		t.Fatal(err)
	}
	deleted := refresh(t, fresh)
	visit(t, deleted, "edge-a", after.Revision(), "delete cert/app/"+renamed.Labels[constants.Domain],
		"delete cert/app/"+blocked.Labels[constants.Domain], "delete cert/app/original")
}

func TestQuotaBlockedScopeChangeRetiresBinding(t *testing.T) {
	ctx := context.Background()
	original := certificate("cert", "app", "original", "uid", "1")
	bucket := stateOf(original).route.bucket()
	client := fake.NewSimpleClientset(original)
	limits := []Option{WithRouteLimit(catalogBuckets)}
	c, store := testControllerWithOptions(client, limits, original)
	refresh(t, c)
	narrow := certificate("cert", "app", "narrow", "uid", "2", "edge-a")
	for i := 0; stateOf(narrow).route.bucket() != bucket; i++ {
		narrow.Labels[constants.Domain] = fmt.Sprintf("narrow-%d", i)
	}
	revise(t, client, store, narrow)
	if err := c.refresh(ctx); err == nil {
		t.Fatal("expected blocked narrowing")
	}
	visit(t, c.Snapshot(), "edge-b", 0, "delete cert/app/original")
	broadAgain := certificate("cert", "app", moreRoutes(stateOf(original).route, 1)[0].Domain, "uid", "3")
	revise(t, client, store, broadAgain)
	restarted, _ := testControllerWithOptions(client, limits, broadAgain)
	if err := restarted.refresh(ctx); err == nil {
		t.Fatal("expected blocked broadening")
	}
	visit(t, restarted.Snapshot(), "edge-b", 0, "delete cert/app/original")
}

func TestQuotaBlockedReplacementDoesNotKeepOldUID(t *testing.T) {
	ctx := context.Background()
	old := certificate("cert", "app", "old", "old-uid", "1")
	client := fake.NewSimpleClientset(old)
	limits := []Option{WithRouteLimit(catalogBuckets)}
	writer, _ := testControllerWithOptions(client, limits, old)
	refresh(t, writer)
	api := client.CoreV1().Secrets(old.Namespace)
	if err := api.Delete(ctx, old.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	replacement := certificate("cert", "app", moreRoutes(stateOf(old).route, 1)[0].Domain, "new-uid", "2")
	if _, err := api.Create(ctx, replacement, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	reader, _ := testControllerWithOptions(client, limits, replacement)
	if err := reader.refresh(ctx); err == nil {
		t.Fatal("expected quota rejection for the replacement")
	}
	visit(t, reader.Snapshot(), "edge-a", 0, "delete cert/app/old")
}

func TestCatalogWriteFailureKeepsLastPlan(t *testing.T) {
	initial := certificate("cert", "app", "old", "u1", "1")
	client := fake.NewSimpleClientset(initial)
	block := true
	for _, verb := range []string{"create", "update"} {
		client.PrependReactor(verb, "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
			if block {
				return true, nil, errors.New("catalog writes blocked")
			}
			return false, nil, nil
		})
	}
	ctx := context.Background()
	c, store := testController(client, initial)
	if err := c.refresh(ctx); err == nil || c.Snapshot() != nil {
		t.Fatal("a failed initial registration published a plan")
	}
	block = false
	first := refresh(t, c)
	block = true
	revise(t, client, store, certificate("cert", "app", "new", "u1", "2"))
	if err := c.refresh(ctx); err == nil || c.Snapshot() != first {
		t.Fatal("failed registration replaced the previous plan")
	}
	visit(t, c.Snapshot(), "node-a", 0, "update cert/app/old")
	block = false
	visit(t, refresh(t, c), "node-a", first.Revision(), "legacy-delete cert/app/old", "update cert/app/new")
}

func TestRunWaitsForInformerAndRefreshesOnEvent(t *testing.T) {
	client := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(client, 0)
	c := New(testCatalogNamespace, client, factory.Core().V1().Secrets())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()
	// Cache sync is the only way to publish even an empty startup plan.
	select {
	case <-done:
		t.Fatal("Run returned before informer started")
	case <-time.After(25 * time.Millisecond):
		if c.Snapshot() != nil {
			t.Fatal("plan published before cache sync")
		}
	}
	factory.Start(ctx.Done())
	if err := wait.PollImmediate(10*time.Millisecond, 5*time.Second, func() (bool, error) { return c.Snapshot() != nil, nil }); err != nil {
		t.Fatal("initial plan was not published after cache sync")
	}
	initialRevision := c.Snapshot().Revision()
	secret := certificate("cert", "app", "domain", "u1", "1")
	if _, err := client.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollImmediate(10*time.Millisecond, 5*time.Second, func() (bool, error) { return c.Snapshot().Revision() > initialRevision, nil }); err != nil {
		t.Fatal("managed informer event did not trigger refresh")
	}
	visit(t, c.Snapshot(), "node-a", initialRevision, "update cert/app/domain")
	updateRevision := c.Snapshot().Revision()
	api := client.CoreV1().Secrets(secret.Namespace)
	if err := api.Delete(ctx, secret.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollImmediate(10*time.Millisecond, 5*time.Second, func() (bool, error) { return c.Snapshot().Revision() > updateRevision, nil }); err != nil {
		t.Fatal("managed delete did not trigger refresh")
	}
	visit(t, c.Snapshot(), "node-a", updateRevision, "delete cert/app/domain")
	deleteRevision := c.Snapshot().Revision()
	replacement := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: secret.Namespace, Name: secret.Name, UID: "u2", ResourceVersion: "2",
	}}
	if _, err := api.Create(ctx, replacement, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := wait.PollImmediate(10*time.Millisecond, 5*time.Second, func() (bool, error) { return c.Snapshot().Revision() > deleteRevision, nil }); err != nil {
		t.Fatal("unmanaged replacement at a historical name did not trigger refresh")
	}
	visit(t, c.Snapshot(), "node-a", deleteRevision, "legacy-delete cert/app/domain")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancellation")
	}
}

func TestCachedKeyDeliveryStopsOnInformerChangeAndRefreshFailure(t *testing.T) {
	ctx := context.Background()
	secret := certificate("cert", "app", "example.com", "uid", "1")
	kube := fake.NewSimpleClientset(secret)
	controller, store := testController(kube, secret)
	if err := controller.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	id := SourceID{Namespace: secret.Namespace, Name: secret.Name}
	revision := controller.Snapshot().Revision()
	if !controller.CanDeliverLive(id, revision) {
		t.Fatal("healthy plan did not authorize current key")
	}
	changed := secret.DeepCopy()
	changed.ResourceVersion = "2"
	if err := store.Update(changed); err != nil {
		t.Fatal(err)
	}
	if controller.CanDeliverLive(id, revision) {
		t.Fatal("old key continued delivery after informer observed rotation")
	}
	if err := store.Update(secret); err != nil {
		t.Fatal(err)
	}
	fail := true
	kube.PrependReactor("list", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		return fail, nil, fmt.Errorf("catalog temporarily unavailable")
	})
	if err := controller.refresh(ctx); err == nil || controller.Snapshot().Revision() != revision {
		t.Fatalf("expected failed refresh with last plan retained, got %v", err)
	}
	if controller.CanDeliverLive(id, revision) {
		t.Fatal("retained plan exposed key material after catalog failure")
	}
	fail = false
	if err := controller.refresh(ctx); err != nil || !controller.CanDeliverLive(id, revision) {
		t.Fatalf("successful no-change refresh did not resume delivery: %v", err)
	}
}

func TestCertificateDeliveryRejectsMislabeledPayloadAndFiltersWireData(t *testing.T) {
	ctx := context.Background()
	secret := certificate("cert", "app", "example.com", "uid", "1")
	secret.Type = corev1.SecretTypeOpaque
	secret.Data = map[string][]byte{"password": []byte("not-a-certificate")}
	kube := fake.NewSimpleClientset(secret)
	controller, store := testController(kube, secret)
	if err := controller.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if len(controller.Snapshot().plans) != 0 || !Managed(secret) {
		t.Fatal("malformed certificate was admitted or allowed through legacy delivery")
	}
	valid := secret.DeepCopy()
	valid.ResourceVersion = "2"
	valid.Data["cert"], valid.Data["key"], valid.Data["ttl"] = []byte("cert"), []byte("key"), []byte("ttl")
	valid.Annotations = map[string]string{"private-annotation": "must not leave cloud"}
	revise(t, kube, store, valid)
	if err := controller.refresh(ctx); err != nil {
		t.Fatal(err)
	}
	messages := visit(t, controller.Snapshot(), "edge", 0, "update cert/app/example.com")
	if len(messages) != 1 {
		t.Fatalf("expected exactly one valid update, got %d", len(messages))
	}
	wire := messages[0].GetContent().(*corev1.Secret)
	if len(wire.Data) != 3 || wire.Data["password"] != nil || len(wire.Annotations) != 0 {
		t.Fatal("wire payload did not restrict delivery to AppSD keys")
	}
}

func TestIncompleteRotationKeepsAdmittedKeyButDoesNotReplayIt(t *testing.T) {
	ctx := context.Background()
	secret := certificate("cert", "app", "example.com", "uid", "1")
	client := fake.NewSimpleClientset(secret)
	controller, store := testController(client, secret)
	visit(t, refresh(t, controller), "edge", 0, "update cert/app/example.com")

	broken := secret.DeepCopy()
	broken.ResourceVersion = "2"
	delete(broken.Data, corev1.TLSPrivateKeyKey)
	revise(t, client, store, broken)
	visit(t, refresh(t, controller), "edge", 0) // Keep existing edge row without propagating old key bytes.
	restarted, _ := testController(client, broken)
	visit(t, refresh(t, restarted), "edge", 0)

	// Incomplete contents cannot protect a route after a change of scope.
	directed := broken.DeepCopy()
	directed.ResourceVersion = "3"
	directed.Labels[constants.NodeName] = "other"
	revise(t, client, store, directed)
	visit(t, refresh(t, controller), "edge", 0, "delete cert/app/example.com")
	if err := controller.refresh(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestStableRefreshSkipsSourceReconciliationButObservesGeneration(t *testing.T) {
	ctx := context.Background()
	kube := fake.NewSimpleClientset()
	controller, _ := testController(kube)
	if err := controller.refreshObserved(ctx, true); err != nil {
		t.Fatal(err)
	}
	// With the same metadata and generation, another refresh cannot reach
	// the lister. The fake catalog is empty, so its identity is unchanged.
	controller.indexed = false
	lister := controller.lister
	controller.lister = nil
	if err := controller.refreshObserved(ctx, true); err != nil {
		t.Fatal(err)
	}
	controller.lister = lister
	secret := certificate("new", "app", "domain", "new-uid", "1")
	if _, err := kube.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := controller.informer.GetStore().Add(secret); err != nil {
		t.Fatal(err)
	}
	atomic.AddUint64(&controller.sourceGeneration, 1)
	if err := controller.refreshObserved(ctx, true); err != nil {
		t.Fatal(err)
	}
	visit(t, controller.Snapshot(), "edge", 0, "update new/app/domain")
}

func TestWithheldSourceKeepsLocallyAdmittedRouteWhenBindingChanges(t *testing.T) {
	ctx := context.Background()
	secret := certificate("cert", "app", "serving.example", "uid", "1")
	client := fake.NewSimpleClientset(secret)
	controller, store := testController(client, secret)
	visit(t, refresh(t, controller), "edge", 0, "update cert/app/serving.example")

	// A different durable binding can only reference an already registered
	// route. It must not override the locally known suffix while withheld.
	maps := client.CoreV1().ConfigMaps(testCatalogNamespace)
	current, err := readCatalog(ctx, maps, nil)
	if err != nil {
		t.Fatal(err)
	}
	replacement := stateOf(secret).route
	replacement.Domain = "different.example"
	if _, err := current.register(ctx, maps, []route{replacement}, current.quota(0)); err != nil {
		t.Fatal(err)
	}
	current, err = readCatalog(ctx, maps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := current.bindings.update(ctx, maps, []binding{{Route: replacement, UID: secret.UID}}); err != nil {
		t.Fatal(err)
	}

	broken := secret.DeepCopy()
	broken.ResourceVersion = "2"
	delete(broken.Data, corev1.TLSPrivateKeyKey)
	revise(t, client, store, broken)
	visit(t, refresh(t, controller), "edge", 0)
	visit(t, refresh(t, controller), "edge", 0) // A subsequent refresh still protects the same suffix.
}

func TestRouteQuotaIgnoresHistoryOutsideAllowlist(t *testing.T) {
	ctx := context.Background()
	template := route{Namespace: "retired", Name: "cert", AppName: "app", Domain: "first"}
	var next route
	for i := 0; ; i++ {
		next = template
		next.Domain = fmt.Sprintf("history-%d", i)
		if next.bucket() == template.bucket() {
			break
		}
	}
	kube := fake.NewSimpleClientset()
	maps := kube.CoreV1().ConfigMaps(testCatalogNamespace)
	initial, err := readCatalog(ctx, maps, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := initial.register(ctx, maps, []route{template, next}, initial.quota(0)); err != nil {
		t.Fatal(err)
	}
	secret := certificate("live", "app", "current", "uid", "1")
	if _, err := kube.CoreV1().Secrets(secret.Namespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	controller, _ := testControllerWithOptions(kube, []Option{WithRouteLimit(32), WithSourceNamespaces([]string{secret.Namespace})}, secret)
	visit(t, refresh(t, controller), "edge", 0, "update live/app/current")
}
