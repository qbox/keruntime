// Package nodeconnection queues CloudHub lifecycle events for EdgeController.
package nodeconnection

import (
	"context"
	"sync"

	"k8s.io/client-go/util/workqueue"

	"github.com/kubeedge/beehive/pkg/core/model"
)

type Event struct {
	Message model.Message
	NodeID  string
}

type pendingNodeReports struct {
	events     []Event
	coalescing bool
}

// Queue keeps per-node FIFO without making the upstream
// dispatcher wait for HTTP. Beyond the shared backlog budget it coalesces
// unstarted events for a node to the latest state. A node may always enqueue
// its first pending event, even if other nodes filled the shared budget.
type Queue struct {
	keys           workqueue.Interface
	mu             sync.Mutex
	pending        map[string]pendingNodeReports
	size, capacity int
	closed         bool
}

func NewQueue(capacity int) *Queue {
	return &Queue{keys: workqueue.New(), pending: make(map[string]pendingNodeReports), capacity: capacity}
}

// Add enqueues a lifecycle event without waiting for any consumer.
func (q *Queue) Add(event Event) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	pending := q.pending[event.NodeID]
	if n := len(pending.events); n > 0 {
		if pending.coalescing {
			pending.events[0] = event
			return
		}
		if q.size >= q.capacity {
			// Collapse the backlog for this node and keep coalescing
			// until the worker takes the latest event.
			q.size -= n - 1
			q.pending[event.NodeID] = pendingNodeReports{events: []Event{event}, coalescing: true}
			return
		}
	} else {
		q.keys.Add(event.NodeID)
	}
	pending.events = append(pending.events, event)
	q.pending[event.NodeID] = pending
	q.size++
}

func (q *Queue) next(node string) Event {
	q.mu.Lock()
	defer q.mu.Unlock()
	pending := q.pending[node]
	event := pending.events[0]
	q.size--
	if len(pending.events) == 1 {
		delete(q.pending, node)
	} else {
		pending.events[0] = Event{}
		pending.events = pending.events[1:]
		q.pending[node] = pending
		q.keys.Add(node) // A worker cannot take this key until Done.
	}
	return event
}

// Start begins reporting. The returned channel closes after shutdown.
func (q *Queue) Start(ctx context.Context, workers int, report func(context.Context, Event)) <-chan struct{} {
	if workers < 1 {
		workers = 1 // Connect events also trigger legacy snapshots.
	}
	var active sync.WaitGroup
	active.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer active.Done()
			q.run(ctx, report)
		}()
	}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		q.mu.Lock()
		q.closed = true
		q.mu.Unlock()
		q.keys.ShutDown()
		active.Wait()
		close(done)
	}()
	return done
}

func (q *Queue) run(ctx context.Context, report func(context.Context, Event)) {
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
