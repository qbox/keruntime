package synccontroller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/beehive/pkg/common"
	beehiveContext "github.com/kubeedge/beehive/pkg/core/context"
	"github.com/kubeedge/beehive/pkg/core/model"
	tf "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/testing"
	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/informers"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

type certsyncTestInformerManager struct {
	informers.Manager
	lister cache.GenericLister
}

func (m certsyncTestInformerManager) GetLister(schema.GroupVersionResource) (cache.GenericLister, error) {
	return m.lister, nil
}

func TestReconcileDomainCertificateObjectSync(t *testing.T) {
	oldConfig := hubconfig.Config
	t.Cleanup(func() { hubconfig.Config = oldConfig })
	beehiveContext.InitContext([]string{common.MsgCtxTypeChannel})
	beehiveContext.AddModule(&common.ModuleInfo{ModuleName: modules.CloudHubModuleName, ModuleType: common.MsgCtxTypeChannel})

	from := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "test-cert", UID: "old-uid", ResourceVersion: "1",
		Labels: map[string]string{constants.ConfigType: constants.Native, constants.AppName: "app", constants.Domain: "example.com", constants.NodeName: "target"},
	}}
	live := from.DeepCopy()
	live.ResourceVersion = "2"
	dynamic := &unstructured.Unstructured{}
	dynamic.SetNamespace(live.Namespace)
	dynamic.SetName(live.Name)
	dynamic.SetUID(live.UID)
	dynamic.SetResourceVersion(live.ResourceVersion)
	dynamic.SetLabels(live.Labels)
	newUID := live.DeepCopy()
	newUID.UID = "new-uid"
	ordinary := live.DeepCopy()
	delete(ordinary.Labels, constants.Domain)

	for _, tc := range []struct {
		name, featureNamespace, wantOperation string
		current                               runtime.Object
	}{
		{"live typed native certificate", "catalog", "", live},
		{"live unstructured native certificate", "catalog", "", dynamic},
		{"disabled feature", "", model.UpdateOperation, live},
		{"ordinary Secret", "catalog", model.UpdateOperation, ordinary},
		{"replaced Secret keeps orphan handling", "catalog", model.DeleteOperation, newUID},
		{"deleted Secret keeps orphan handling", "catalog", model.DeleteOperation, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hubconfig.Config.DomainCertificateSyncNamespace = tc.featureNamespace
			hubconfig.Config.DomainCertificateSyncSourceNamespaces = []string{from.Namespace}
			index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
			if tc.current != nil {
				if err := index.Add(tc.current); err != nil {
					t.Fatal(err)
				}
			}
			sctl := &SyncController{informerManager: certsyncTestInformerManager{lister: cache.NewGenericLister(index, corev1.Resource("secrets"))}}
			sync := tf.NewObjectSync(from, "Secret")
			end := model.NewMessage("")
			go func() {
				sctl.reconcileObjectSync(sync)
				beehiveContext.Send(modules.CloudHubModuleName, *end)
			}()
			var got []string
			for {
				msg, err := beehiveContext.Receive(modules.CloudHubModuleName)
				if err != nil {
					t.Fatal(err)
				}
				if msg.GetID() == end.GetID() {
					break
				}
				got = append(got, msg.GetOperation())
			}
			if tc.wantOperation == "" {
				if len(got) != 0 {
					t.Errorf("live native certificate should not be synced, got %v", got)
				}
			} else if len(got) != 1 || got[0] != tc.wantOperation {
				t.Errorf("got operations %v, want [%s]", got, tc.wantOperation)
			}
		})
	}
}
