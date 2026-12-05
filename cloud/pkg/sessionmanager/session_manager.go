package sessionmanager

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	"github.com/kubeedge/kubeedge/cloud/pkg/sessionmanager/identity"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/cloudcore/v1alpha1"
	"k8s.io/klog/v2"
)

// NodeSession is the interface for node session. Each edge node has a NodeSession, which is used to manage the connection with the edge node.
type NodeSession interface {
	GetNodeID() string
	// GetNodeConnectedCloudID return the id which the cloud node connect to.
	GetNodeConnectedCloudID() string

	// KeepAliveMessage receive keepalive message from edge node
	KeepAliveMessage()
	// KeepAliveCheck A goroutine running KeepAliveCheck is started for each connection.
	KeepAliveCheck()

	// SendAckMessage loops forever sending message that require acknowledgment
	// to the edge node until an error is encountered (or the connection is closed).
	SendAckMessage()
	// SendNoAckMessage loops forever sending the message that does not require acknowledgment
	// to the edge node until an error is encountered (or the connection is closed).
	SendNoAckMessage()

	ReceiveMessageAck(parentID string)

	// Start the main goroutine responsible for serving node session
	Start()
	// Terminating terminates the node session and it is called when the client goes offline,
	// It will shutdown the message queue and the goroutine associated with it will exit.
	Terminating()

	// SetTerminateErr set the terminate error code.
	SetTerminateErr(terminateErr int32)
	// GetTerminateErr return terminate code.
	GetTerminateErr() int32

	// GetNodeMessagePool return the common.NodeMessagePool
	GetNodeMessagePool() *common.NodeMessagePool
}

// SessionManager is the manager for node session, and itself have a Identity to store the cloud identity.
type SessionManager struct {
	Identity *identity.CloudIdentity
	// NodeNumber is the number of currently connected edge
	// nodes for single cloudHub instance
	NodeNumber int32
	// NodeLimit is the maximum number of edge nodes that can
	// connected to single cloudHub instance
	NodeLimit int32
	// NodeSessions maps a node ID to NodeSession
	NodeSessions sync.Map
	// Serialize replacement and removal so an old session cannot remove its successor.
	sessionMu sync.Mutex
}

// NewSessionManager initializes a new SessionManager
func NewSessionManager(modules *v1alpha1.Modules) *SessionManager {
	return &SessionManager{
		Identity:     identity.NewCloudIdentity(modules),
		NodeLimit:    modules.CloudHub.NodeLimit,
		NodeSessions: sync.Map{},
	}
}

// AddSession registers a session if there is room or it replaces the same
// node's session. The limit check and insertion are atomic across node IDs.
func (sm *SessionManager) AddSession(session NodeSession) bool {
	nodeID := session.GetNodeID()

	sm.sessionMu.Lock()
	old, exists := sm.GetSession(nodeID)
	if !exists && sm.ReachLimit() {
		sm.sessionMu.Unlock()
		return false
	}
	sm.NodeSessions.Store(nodeID, session)
	if !exists {
		monitor.ConnectedNodes.Set(float64(atomic.AddInt32(&sm.NodeNumber, 1)))
	}
	sm.sessionMu.Unlock()

	if exists && old != session {
		klog.Warningf("session exists for %s, close old session", nodeID)
		old.Terminating()
	}
	return true
}

// DeleteSession removes session only if it still owns the node connection.
func (sm *SessionManager) DeleteSession(session NodeSession) bool {
	sm.sessionMu.Lock()
	defer sm.sessionMu.Unlock()

	cacheSession, exist := sm.GetSession(session.GetNodeID())
	if !exist || cacheSession != session {
		return false
	}

	sm.NodeSessions.Delete(session.GetNodeID())
	monitor.ConnectedNodes.Set(float64(atomic.AddInt32(&sm.NodeNumber, -1)))
	return true
}

// GetSession get the node session for the node
func (sm *SessionManager) GetSession(nodeID string) (NodeSession, bool) {
	ons, exists := sm.NodeSessions.Load(nodeID)
	if exists {
		return ons.(NodeSession), true
	}

	return nil, false
}

// ReachLimit checks whether the connected nodes exceeds the node limit number
func (sm *SessionManager) ReachLimit() bool {
	return atomic.LoadInt32(&sm.NodeNumber) >= sm.NodeLimit
}

// KeepAliveMessage receive keepalive message from edge node
func (sm *SessionManager) KeepAliveMessage(nodeID string) error {
	session, exist := sm.GetSession(nodeID)
	if !exist {
		return fmt.Errorf("session not found for node %s", nodeID)
	}

	session.KeepAliveMessage()
	return nil
}

// ReceiveMessageAck receive the message ack from edge node
func (sm *SessionManager) ReceiveMessageAck(nodeID, parentID string) error {
	session, exist := sm.GetSession(nodeID)
	if !exist {
		return fmt.Errorf("session not found for node %s", nodeID)
	}

	session.ReceiveMessageAck(parentID)
	return nil
}

// IsNodeConnectSelf find the node connected cloud, with is self.
func (sm *SessionManager) IsNodeConnectSelf(nodeID string) (string, bool) {
	nodeSession, exist := sm.GetSession(nodeID)
	if !exist {
		return "", false
	}

	isSelf := sm.IsCloudSelf(nodeSession.GetNodeConnectedCloudID())
	return nodeSession.GetNodeConnectedCloudID(), isSelf
}

// GetCloudID return this running cloud core id.
func (sm *SessionManager) GetCloudID() string {
	return sm.Identity.CloudID()
}

// IsCloudSelf return is the cloud core id itself.
func (sm *SessionManager) IsCloudSelf(id string) bool {
	return sm.Identity.CloudID() == id
}
