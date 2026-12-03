package controller

import (
	"context"
	"sync"

	"k8s.io/client-go/util/workqueue"

	"github.com/kubeedge/beehive/pkg/core/model"
)

type nodeConnectionEvent struct {
	msg    model.Message
	nodeID string
}

type pendingNodeReports struct {
	events     []nodeConnectionEvent
	coalescing bool
}

// nodeConnectionQueue keeps per-node FIFO without making the upstream
// dispatcher wait for HTTP. Beyond the shared backlog budget it coalesces
// unstarted events for a node to the latest state. A node may always enqueue
// its first pending event, even if other nodes filled the shared budget.
type nodeConnectionQueue struct {
	keys           workqueue.Interface
	mu             sync.Mutex
	pending        map[string]pendingNodeReports
	size, capacity int
}

func newNodeConnectionQueue(capacity int) *nodeConnectionQueue {
	return &nodeConnectionQueue{keys: workqueue.New(), pending: make(map[string]pendingNodeReports), capacity: capacity}
}

func (q *nodeConnectionQueue) add(event nodeConnectionEvent) {
	q.mu.Lock()
	defer q.mu.Unlock()
	pending := q.pending[event.nodeID]
	if n := len(pending.events); n > 0 {
		if pending.coalescing {
			pending.events[0] = event
			return
		}
		if q.size >= q.capacity {
			// Collapse the backlog for this node and keep coalescing
			// until the worker takes the latest event.
			q.size -= n - 1
			q.pending[event.nodeID] = pendingNodeReports{events: []nodeConnectionEvent{event}, coalescing: true}
			return
		}
	} else {
		q.keys.Add(event.nodeID)
	}
	pending.events = append(pending.events, event)
	q.pending[event.nodeID] = pending
	q.size++
}

func (q *nodeConnectionQueue) next(node string) nodeConnectionEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	pending := q.pending[node]
	event := pending.events[0]
	q.size--
	if len(pending.events) == 1 {
		delete(q.pending, node)
	} else {
		pending.events[0] = nodeConnectionEvent{}
		pending.events = pending.events[1:]
		q.pending[node] = pending
		q.keys.Add(node) // A worker cannot take this key until Done.
	}
	return event
}

func (q *nodeConnectionQueue) start(ctx context.Context, workers int, report func(context.Context, nodeConnectionEvent)) {
	if workers < 1 {
		workers = 1 // Connect events also trigger legacy snapshots.
	}
	go func() {
		<-ctx.Done()
		q.keys.ShutDown()
	}()
	for i := 0; i < workers; i++ {
		go q.run(ctx, report)
	}
}

func (q *nodeConnectionQueue) run(ctx context.Context, report func(context.Context, nodeConnectionEvent)) {
	for ctx.Err() == nil {
		item, shutdown := q.keys.Get()
		if shutdown {
			return
		}
		if ctx.Err() == nil {
			report(ctx, q.next(item.(string)))
		}
		q.keys.Done(item)
	}
}
