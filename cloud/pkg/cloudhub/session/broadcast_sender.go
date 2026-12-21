package session

import (
	"errors"

	"golang.org/x/time/rate"
	"k8s.io/client-go/util/workqueue"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
)

// Only journaled broadcast upserts use this worker. Store identities here,
// never copies of Secrets. Deletes, revocations, directed Secrets and query
// responses must not wait behind the cold-start certificate backlog.
type broadcastKey struct{ uid, messageID string }
type broadcastSender struct {
	queue workqueue.RateLimitingInterface
	limit *rate.Limiter
}

func newBroadcastSender(perSecond int) *broadcastSender {
	return &broadcastSender{queue: workqueue.NewRateLimitingQueue(workqueue.DefaultControllerRateLimiter()), limit: rate.NewLimiter(rate.Limit(perSecond), 1)}
}

func (ns *NodeSession) sendBroadcasts() {
	q := ns.broadcasts.queue
	for ns.ctx.Err() == nil {
		item, quit := q.Get()
		if quit {
			return
		}
		k := item.(broadcastKey)
		err := ns.sendBroadcast(k)
		if errors.Is(err, ErrWaitTimeout) {
			monitor.ObjectSyncDeliveryEvents.WithLabelValues("legacy_broadcast_ack_timeout").Inc()
			q.AddRateLimited(item)
		} else {
			q.Forget(item)
		}
		q.Done(item)
		if err != nil && !errors.Is(err, ErrWaitTimeout) && !errors.Is(err, errCheckpointRequeued) && ns.ctx.Err() == nil {
			ns.SetTerminateErr(TransportErr)
			ns.Terminating()
			return
		}
	}
}

func (ns *NodeSession) sendBroadcast(k broadcastKey) error {
	msg, err := ns.nodeMessagePool.GetAckMessage(k.uid)
	if err != nil || msg.GetID() != k.messageID {
		return nil
	}
	ref, err := ns.checkpointReference(msg)
	if err != nil {
		return err
	}
	wire := common.DeepCopy(msg)
	common.TrimMessage(wire)
	// Repeat journal admission and the supersession check at each guarded
	// write, after the rate limiter. Never fall back to a per-node checkpoint.
	_, err = ns.sendJournaledLegacyBroadcast(wire, msg, k.uid, ref, true)
	return err
}
