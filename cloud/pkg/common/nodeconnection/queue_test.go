package nodeconnection

import (
	"testing"

	hubcommon "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	hubmodel "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/model"
)

func TestNodeConnectionQueueDoesNotBlockOnBacklog(t *testing.T) {
	q := NewQueue(2)
	add := func(node string, connected bool) {
		msg := hubcommon.ConstructConnectMessage(&hubmodel.HubInfo{NodeID: node}, connected)
		q.Add(Event{Message: *msg, NodeID: node})
	}
	add("slow", false)
	first, _ := q.keys.Get() // Simulate a worker stalled with this node in flight.
	if got := q.next(first.(string)); got.Message.GetOperation() != hubmodel.OpDisConnect {
		t.Fatal("first report was not the disconnect")
	}
	for i := 0; i < 1000; i++ {
		add("slow", false)
		add("slow", true)
	}
	add("other", true)
	if q.size != 2 || len(q.pending["slow"].events) != 1 {
		t.Fatalf("expected bounded backlog and room for a different node, pending=%d", q.size)
	}
	if q.keys.Len() != 1 {
		t.Fatal("work queue dispatched the busy node twice or blocked the other node")
	}
	other, _ := q.keys.Get()
	otherEvent := q.next(other.(string))
	if other != "other" || otherEvent.Message.GetOperation() != hubmodel.OpConnect {
		t.Fatal("different node could not progress independently")
	}
	q.keys.Done(other)
	q.keys.Done(first)
	if q.keys.Len() != 1 {
		t.Fatal("lost the pending node report")
	}
	key, _ := q.keys.Get()
	event := q.next(key.(string))
	if got := event.Message.GetOperation(); got != hubmodel.OpConnect {
		t.Fatalf("got %s; want the latest connect after coalescing", got)
	}
	q.keys.Done(key)
	if q.size != 0 || q.keys.Len() != 0 {
		t.Fatal("did not drain report queue")
	}
}
