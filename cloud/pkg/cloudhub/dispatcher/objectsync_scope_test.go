package dispatcher

import (
	"testing"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	v2 "github.com/kubeedge/kubeedge/edge/pkg/metamanager/dao/v2"
)

func TestReliableNamespaceScope(t *testing.T) {
	for _, tc := range []struct {
		configured, namespace string
		want                  bool
	}{
		{"", "unrelated", true},
		{"owned", "owned", true},
		{"owned", "unrelated", false},
		{"owned", v2.NullNamespace, true},
	} {
		r, err := messagelayer.BuildResource("node1", tc.namespace, "pod", "example")
		if err != nil {
			t.Fatal(err)
		}
		d := &messageDispatcher{objectSyncNamespace: tc.configured}
		// Force-enqueue operations use the same scope as normal versioned updates.
		for _, op := range []string{beehivemodel.InsertOperation, beehivemodel.UpdateOperation, beehivemodel.ResponseOperation, beehivemodel.DeleteOperation} {
			m := beehivemodel.NewMessage("").BuildRouter("edgecontroller", "resource", r, op)
			if got := d.withinReliableScope(m); got != tc.want {
				t.Fatalf("scope=%q namespace=%q op=%s accepted=%v want %v", tc.configured, tc.namespace, op, got, tc.want)
			}
		}
	}
}
