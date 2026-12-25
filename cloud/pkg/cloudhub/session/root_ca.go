package session

import (
	"errors"
	"sync"

	v1 "k8s.io/api/core/v1"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/viaduct/pkg/conn"
)

var errRootCASuperseded = errors.New("root CA message superseded by deletion or replacement")

// One immutable snapshot per session, for the primary namespace only.
// Both workers check it on every wire attempt, including ACK retries.
type rootCAOrder struct {
	sync.Mutex
	resource string
	version  uint64
	latest   *v1.ConfigMap
}

// WithRootCAQueryPriority is called before the session is published. A
// write lock cannot order receipt across independent QUIC streams.
func (ns *NodeSession) WithRootCAQueryPriority(namespace string) {
	if _, ok := ns.connection.(*conn.WSConnection); !ok || namespace == "" || ns.checkpointStore == nil {
		return
	}
	ns.rootCA = &rootCAOrder{resource: namespace + "/" + model.ResourceTypeConfigmap + "/kube-root-ca.crt"}
	ns.nodeMessagePool.OrderedRootCA = true
}

// Caller holds the lock through the transport write, never through an ACK.
// Keep each request's parent ID and each reliable operation's own ACK and
// checkpoint. A retry may carry fresher data for the same UID, but the ACK
// must not confirm a higher version than the queued operation.
func (o *rootCAOrder) prepare(msg *model.Message) (*model.Message, error) {
	cm, ok := msg.GetContent().(*v1.ConfigMap)
	if !ok || cm == nil || cm.UID == "" || cm.Namespace+"/"+model.ResourceTypeConfigmap+"/"+cm.Name != o.resource {
		return msg, nil
	}
	rv, err := checkpoint.ParseVersion(cm.ResourceVersion)
	if err != nil || rv == 0 || cm.ResourceVersion != msg.GetResourceVersion() {
		return msg, nil
	}
	switch msg.GetOperation() {
	case model.DeleteOperation:
		if rv < o.version {
			return nil, errRootCASuperseded
		}
		o.version, o.latest = rv, nil
	case model.ResponseOperation, model.InsertOperation, model.UpdateOperation:
		if rv > o.version {
			o.version, o.latest = rv, cm
		} else if o.latest == nil || cm.UID != o.latest.UID {
			return nil, errRootCASuperseded
		} else if rv < o.version {
			return common.DeepCopy(msg).SetResourceVersion(o.latest.ResourceVersion).FillBody(o.latest), nil
		}
	}
	return msg, nil
}
