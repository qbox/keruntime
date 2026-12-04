package util

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/cloud/pkg/common/client"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
)

// GetEdgeNodes returns the names of edge nodes that report Ready.
func GetEdgeNodes() ([]string, error) {
	kubeClient := client.GetKubeClient()
	nodeList, err := kubeClient.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		klog.Warningf("query edge nodes failed: %v", err)
		return nil, err
	}
	return readyEdgeNodeNames(nodeList.Items), nil
}

func readyEdgeNodeNames(nodes []corev1.Node) []string {
	var names []string
	for i := range nodes {
		node := &nodes[i]
		if _, ok := node.Labels[constants.EdgeNodeLabel]; !ok {
			continue
		}
		// Newly registered edge nodes may not have posted any conditions.
		// Ready is identified by type, not by position in the array.
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady {
				if condition.Status == corev1.ConditionTrue {
					names = append(names, node.Name)
				}
				break
			}
		}
	}
	return names
}
