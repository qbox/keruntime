package controller

import (
	"testing"

	v1 "k8s.io/api/core/v1"

	"github.com/kubeedge/beehive/pkg/core/model"
	edgeapi "github.com/kubeedge/kubeedge/common/types"
)

func TestOrphanPodDeleteUsesReportedUID(t *testing.T) {
	status := *model.NewMessage("").BuildRouter("", "", "node/edge-1/default/podstatus", model.UpdateOperation)
	reported := edgeapi.PodStatusRequest{Name: "streamd", UID: "old-pod"}
	del, err := orphanPodDelete(status, "default", reported)
	if err != nil {
		t.Fatal(err)
	}
	pod, ok := del.Content.(*v1.Pod)
	if !ok || pod.UID != reported.UID || pod.Name != "streamd" || pod.Namespace != "default" ||
		del.GetOperation() != model.DeleteOperation || del.GetResource() != "node/edge-1/default/pod/streamd" {
		t.Fatalf("wrong downstream delete: %v", del)
	}
	reported.UID = ""
	if del, err = orphanPodDelete(status, "default", reported); err == nil || del != nil {
		t.Fatal("missing UID allowed name-only delete")
	}
}
