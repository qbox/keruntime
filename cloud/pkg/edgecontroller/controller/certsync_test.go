package controller

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/core/model"
	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

type certsyncRecordingLayer struct {
	messagelayer.MessageLayer
	sent, responses []model.Message
}

func (l *certsyncRecordingLayer) Send(msg model.Message) error {
	l.sent = append(l.sent, msg)
	return nil
}

func (l *certsyncRecordingLayer) Response(msg model.Message) error {
	l.responses = append(l.responses, msg)
	return nil
}

func TestDomainCertificateLegacyRoutes(t *testing.T) {
	const catalogName = "kubeedge-certsync-routes-00-00000000"
	const catalogNamespace = "catalog"
	oldConfig := hubconfig.Config
	t.Cleanup(func() { hubconfig.Config = oldConfig })

	broadcast := &v1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "broadcast", ResourceVersion: "1",
		Labels: map[string]string{constants.ConfigType: constants.Native, constants.AppName: "app", constants.Domain: "example.com"},
	}}
	directed := broadcast.DeepCopy()
	directed.Name = "directed"
	directed.Labels[constants.NodeName] = "target"
	emptyTarget := directed.DeepCopy()
	emptyTarget.Name = "empty-target"
	emptyTarget.Labels[constants.NodeName] = ""
	ordinary := directed.DeepCopy()
	ordinary.Name = "ordinary"
	delete(ordinary.Labels, constants.Domain)
	delete(ordinary.Labels, constants.NodeName)
	outsideSource := broadcast.DeepCopy()
	outsideSource.Namespace = "outside"
	secrets := []*v1.Secret{broadcast, directed, emptyTarget, ordinary, outsideSource}

	catalog := &v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: catalogNamespace, Name: catalogName, ResourceVersion: "1", Labels: map[string]string{"certsync.kubeedge.io/catalog": "routes-v1"}}}
	otherNamespace := catalog.DeepCopy()
	otherNamespace.Namespace = "default"
	ordinaryConfigMap := catalog.DeepCopy()
	ordinaryConfigMap.Name = "ordinary"
	prefixOnly := catalog.DeepCopy()
	prefixOnly.Namespace = "tenant"
	prefixOnly.Labels = nil
	configMaps := []*v1.ConfigMap{catalog, otherNamespace, ordinaryConfigMap, prefixOnly}

	secretIndex := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, secret := range secrets {
		if err := secretIndex.Add(secret); err != nil {
			t.Fatal(err)
		}
	}
	configMapIndex := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, cm := range configMaps {
		if err := configMapIndex.Add(cm); err != nil {
			t.Fatal(err)
		}
	}
	layer := &certsyncRecordingLayer{}
	uc := &UpstreamController{
		messageLayer:    layer,
		secretLister:    corelisters.NewSecretLister(secretIndex),
		configMapLister: corelisters.NewConfigMapLister(configMapIndex),
	}

	hubconfig.Config = hubconfig.Configure{}
	uc.dispatchSecretList("node", secrets)
	uc.dispatchConfigMapList("node", configMaps)
	if got, want := len(layer.sent), len(secrets)+len(configMaps)-2; got != want || layer.sent[got-1].GetContent() != prefixOnly {
		t.Errorf("disabled feature: expected eligible Secrets and all ConfigMaps, got %d messages", got)
	}

	hubconfig.Config.DomainCertificateSyncNamespace = catalogNamespace
	hubconfig.Config.DomainCertificateSyncSourceNamespaces = []string{broadcast.Namespace}
	layer.sent = nil
	uc.dispatchSecretList("node", secrets)
	uc.dispatchConfigMapList("node", configMaps)
	if len(layer.sent) != 5 || layer.sent[0].GetContent() != ordinary || layer.sent[1].GetContent() != outsideSource || layer.sent[2].GetContent() != otherNamespace || layer.sent[3].GetContent() != ordinaryConfigMap || layer.sent[4].GetContent() != prefixOnly {
		t.Errorf("enabled feature: expected only unmanaged Secrets and non-catalog ConfigMaps, got %d messages", len(layer.sent))
	}

	for _, tc := range []struct {
		name, node, namespace, kind, resource string
		wantNotFound                          bool
	}{
		{"broadcast Secret", "node", broadcast.Namespace, model.ResourceTypeSecret, broadcast.Name, true},
		{"directed Secret for target", "target", directed.Namespace, model.ResourceTypeSecret, directed.Name, true},
		{"directed Secret for another node", "node", directed.Namespace, model.ResourceTypeSecret, directed.Name, true},
		{"empty target", "node", emptyTarget.Namespace, model.ResourceTypeSecret, emptyTarget.Name, true},
		{"outside allowlist", "node", outsideSource.Namespace, model.ResourceTypeSecret, outsideSource.Name, false},
		{"catalog prefix without label", "node", prefixOnly.Namespace, model.ResourceTypeConfigmap, prefixOnly.Name, false},
		{"ordinary Secret", "node", ordinary.Namespace, model.ResourceTypeSecret, ordinary.Name, false},
		{"internal catalog", "node", catalog.Namespace, model.ResourceTypeConfigmap, catalog.Name, true},
		{"same catalog name outside internal namespace", "node", otherNamespace.Namespace, model.ResourceTypeConfigmap, otherNamespace.Name, false},
		{"ordinary ConfigMap in catalog namespace", "node", ordinaryConfigMap.Namespace, model.ResourceTypeConfigmap, ordinaryConfigMap.Name, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource, err := messagelayer.BuildResource(tc.node, tc.namespace, tc.kind, tc.resource)
			if err != nil {
				t.Fatal(err)
			}
			req := model.NewMessage("").BuildRouter("metaManager", constants.GroupResource, resource, model.QueryOperation)
			layer.responses = nil
			queryInner(uc, *req, tc.kind)
			if len(layer.responses) != 1 {
				t.Fatalf("got %d Responses, want 1", len(layer.responses))
			}
			resp := layer.responses[0]
			if resp.GetOperation() != model.ResponseOperation || resp.GetResource() != resource {
				t.Fatalf("changed Response routing: operation %q resource %q", resp.GetOperation(), resp.GetResource())
			}
			if tc.wantNotFound {
				if err, ok := resp.GetContent().(error); !ok || !errors.IsNotFound(err) {
					t.Errorf("expected a NotFound Response, got %T", resp.GetContent())
				}
				return
			}
			obj, ok := resp.GetContent().(metav1.Object)
			if !ok || obj.GetName() != tc.resource || obj.GetNamespace() != tc.namespace || resp.GetResourceVersion() != "1" {
				t.Fatalf("expected an unwrapped object Response, got %T with resource version %q", resp.GetContent(), resp.GetResourceVersion())
			}
		})
	}

	hubconfig.Config = hubconfig.Configure{}
	for _, secret := range secrets {
		obj, err := kubeClientGet(uc, secret.Namespace, secret.Name, model.ResourceTypeSecret, model.Message{})
		if err != nil || obj != secret {
			t.Errorf("disabled feature changed query for %s: %v", secret.Name, err)
		}
	}
	for _, cm := range []*v1.ConfigMap{catalog, otherNamespace} {
		if obj, err := kubeClientGet(uc, cm.Namespace, cm.Name, model.ResourceTypeConfigmap, model.Message{}); err != nil || obj != cm {
			t.Errorf("disabled feature excluded ConfigMap %s/%s: %v", cm.Namespace, cm.Name, err)
		}
	}
}

func TestCloudHubCredentialsStayOutOfLegacySecretPaths(t *testing.T) {
	oldConfig := hubconfig.Config
	t.Cleanup(func() { hubconfig.Config = oldConfig })
	hubconfig.Config = hubconfig.Configure{}
	hubconfig.Config.StateNamespace = "state"
	secrets := []*v1.Secret{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "state", Name: hubconfig.CaSecretName}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "kubeedge", Name: hubconfig.TokenSecretName}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "another-state", Name: hubconfig.CloudCoreSecretName},
			Data: map[string][]byte{hubconfig.CloudCoreKeyDataName: []byte("not-for-edge")}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "workloads", Name: hubconfig.CaSecretName}},
	}
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for _, secret := range secrets {
		if err := index.Add(secret); err != nil {
			t.Fatal(err)
		}
	}
	layer := &certsyncRecordingLayer{}
	controller := &UpstreamController{messageLayer: layer, secretLister: corelisters.NewSecretLister(index)}
	controller.dispatchSecretList("edge", secrets)
	if len(layer.sent) != 1 || layer.sent[0].GetContent() != secrets[3] {
		t.Fatal("reconnect should replay only the ordinary same-named Secret")
	}
	for _, secret := range secrets[:3] {
		_, err := kubeClientGet(controller, secret.Namespace, secret.Name, model.ResourceTypeSecret, model.Message{})
		if !errors.IsNotFound(err) {
			t.Fatalf("credential query should be hidden: %s/%s: %v", secret.Namespace, secret.Name, err)
		}
	}
}
