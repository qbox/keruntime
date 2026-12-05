package iptables

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
)

func TestTunnelPortReadsConfiguredStateNamespace(t *testing.T) {
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	for ns, record := range map[string]string{
		"kubeedge": `{"ipTunnelPort":{"127.0.0.1":10004}}`,
		"isolated": `{"ipTunnelPort":{"127.0.0.1":10005}}`,
	} {
		if err := index.Add(&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: modules.TunnelPort, Annotations: map[string]string{modules.TunnelPortRecordAnnotationKey: record},
		}}); err != nil {
			t.Fatal(err)
		}
	}

	manager := &Manager{stateNamespace: "isolated", cmLister: corev1listers.NewConfigMapLister(index)}
	got, err := manager.getLatestTunnelPortRecords()
	if err != nil || got.IPTunnelPort["127.0.0.1"] != 10005 {
		t.Fatalf("did not read isolated tunnelport: %v, %v", got, err)
	}
}
