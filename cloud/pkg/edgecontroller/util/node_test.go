package util

import (
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

func TestReadyEdgeNodeNames(t *testing.T) {
	newEdge := func(name string, conditions ...corev1.NodeCondition) corev1.Node {
		return corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{constants.EdgeNodeLabel: ""},
			},
			Status: corev1.NodeStatus{Conditions: conditions},
		}
	}
	ready := corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionTrue}
	disk := corev1.NodeCondition{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse}
	nonEdge := newEdge("not-an-edge", ready)
	nonEdge.Labels = nil
	nodes := []corev1.Node{
		newEdge("newly-registered"),
		newEdge("no-ready-condition", disk),
		newEdge("not-ready", corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionFalse}),
		newEdge("unknown", corev1.NodeCondition{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}),
		nonEdge,
		newEdge("ready-not-last", ready, disk),
		newEdge("ready-last", disk, ready),
	}
	want := []string{"ready-not-last", "ready-last"}
	if got := readyEdgeNodeNames(nodes); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
