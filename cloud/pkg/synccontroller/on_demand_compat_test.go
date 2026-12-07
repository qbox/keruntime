/*
Copyright The KubeEdge Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package synccontroller

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kubeinformers "k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/informers"
	syncapi "github.com/kubeedge/kubeedge/pkg/apis/reliablesyncs/v1alpha1"
	crdfake "github.com/kubeedge/kubeedge/pkg/client/clientset/versioned/fake"
	crdinformers "github.com/kubeedge/kubeedge/pkg/client/informers/externalversions"
)

type noSourceLookup struct {
	informers.Manager
	t *testing.T
}

func (m noSourceLookup) GetLister(resource schema.GroupVersionResource) (cache.GenericLister, error) {
	m.t.Fatalf("legacy reconciliation tried to look up the source of an on-demand checkpoint: %s", resource)
	return nil, nil
}

func TestLegacySyncControllerPreservesOnDemandCheckpoints(t *testing.T) {
	const node, ns = "retired-edge", "workloads"
	for _, phase := range []struct {
		name    string
		cleanup bool
	}{
		{name: "startup and node deletion cleanup", cleanup: true},
		{name: "periodic reconciliation"},
	} {
		t.Run(phase.name, func(t *testing.T) {
			objects := []*syncapi.ObjectSync{{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: checkpoint.Name(node, "pod-uid")},
				Spec:       syncapi.ObjectSyncSpec{ObjectAPIVersion: "v1", ObjectKind: "Pod", ObjectName: "workload"},
			}}
			clusterObjects := []*syncapi.ClusterObjectSync{{
				ObjectMeta: metav1.ObjectMeta{Name: checkpoint.Name(node, "node-uid")},
				Spec:       syncapi.ObjectSyncSpec{ObjectAPIVersion: "v1", ObjectKind: "Node", ObjectName: node},
			}}
			wantDeletes := map[string]string{}
			if phase.cleanup {
				// The node lister is empty, so true legacy keys are garbage.
				legacyName := BuildObjectSyncName(node, "legacy-uid")
				objects = append(objects, &syncapi.ObjectSync{
					ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: legacyName},
				})
				clusterObjects = append(clusterObjects, &syncapi.ClusterObjectSync{
					ObjectMeta: metav1.ObjectMeta{Name: legacyName},
				})
				wantDeletes["objectsyncs"] = legacyName
				wantDeletes["clusterobjectsyncs"] = legacyName
			}

			var tracked []runtime.Object
			for _, record := range objects {
				tracked = append(tracked, record)
			}
			for _, record := range clusterObjects {
				tracked = append(tracked, record)
			}
			client := crdfake.NewSimpleClientset(tracked...)
			factory := crdinformers.NewSharedInformerFactory(client, 0).Reliablesyncs().V1alpha1()
			objectInformer, clusterInformer := factory.ObjectSyncs(), factory.ClusterObjectSyncs()
			for _, record := range objects {
				if err := objectInformer.Informer().GetIndexer().Add(record); err != nil {
					t.Fatal(err)
				}
			}
			for _, record := range clusterObjects {
				if err := clusterInformer.Informer().GetIndexer().Add(record); err != nil {
					t.Fatal(err)
				}
			}
			controller := &SyncController{
				crdclient:               client,
				informerManager:         noSourceLookup{t: t},
				nodeLister:              kubeinformers.NewSharedInformerFactory(kubefake.NewSimpleClientset(), 0).Core().V1().Nodes().Lister(),
				objectSyncLister:        objectInformer.Lister(),
				clusterObjectSyncLister: clusterInformer.Lister(),
			}
			if phase.cleanup {
				controller.deleteObjectSyncs()
				controller.deleteClusterObjectSyncs()
			} else {
				controller.reconcileObjectSyncs()
				controller.reconcileClusterObjectSyncs()
			}
			for _, action := range client.Actions() {
				kind := action.GetResource().Resource
				deletion, ok := action.(clienttesting.DeleteAction)
				if !ok || wantDeletes[kind] == "" || deletion.GetName() != wantDeletes[kind] {
					t.Fatalf("unexpected checkpoint API action: %#v", action)
				}
				delete(wantDeletes, kind)
			}
			if len(wantDeletes) != 0 {
				t.Fatalf("legacy garbage collection did not delete %v", wantDeletes)
			}
		})
	}
}
