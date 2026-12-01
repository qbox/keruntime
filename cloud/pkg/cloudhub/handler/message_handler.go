/*
Copyright 2022 The KubeEdge Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

   http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package handler

import (
	"sync"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/dispatcher"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/sessionmanager"
	reliableclient "github.com/kubeedge/kubeedge/pkg/client/clientset/versioned"
	"github.com/kubeedge/viaduct/pkg/conn"
	"github.com/kubeedge/viaduct/pkg/mux"
)

type Handler interface {
	// HandleConnection is invoked when a new connection arrives
	HandleConnection(connection conn.Connection)

	// HandleMessage is invoked when a new message arrives.
	HandleMessage(container *mux.MessageContainer, writer mux.ResponseWriter)

	// OnEdgeNodeConnect is invoked when a new connection is established
	OnEdgeNodeConnect(info *model.HubInfo, connection conn.Connection) error

	// OnEdgeNodeDisconnect is invoked when a connection is lost
	OnEdgeNodeDisconnect(info *model.HubInfo, connection conn.Connection)
}

func NewMessageHandler(
	KeepaliveInterval int,
	manager *sessionmanager.SessionManager,
	reliableClient reliableclient.Interface,
	dispatcher dispatcher.MessageDispatcher,
	certificateSync *certsync.Controller,
	certificateRate *rate.Limiter) Handler {
	messageHandler := &messageHandler{
		KeepaliveInterval: KeepaliveInterval,
		SessionManager:    manager,
		MessageDispatcher: dispatcher,
		reliableClient:    reliableClient,
		certificateSync:   certificateSync,
		certificateRate:   certificateRate,
	}

	// init handler that process upstream message
	messageHandler.initServerEntries()

	return messageHandler
}

type messageHandler struct {
	KeepaliveInterval int

	// SessionManager
	SessionManager *sessionmanager.SessionManager

	// MessageDispatcher
	MessageDispatcher dispatcher.MessageDispatcher

	// reliableClient
	reliableClient  reliableclient.Interface
	certificateSync *certsync.Controller
	certificateRate *rate.Limiter

	lifecycleMu sync.Mutex
	lifecycles  map[string]*nodeLifecycle
}

type nodeLifecycle struct {
	sync.Mutex
	users int // guarded by lifecycleMu
}

// lockNodeLifecycle serializes membership changes and event publication for one
// node without blocking other nodes behind a slow event consumer.
func (mh *messageHandler) lockNodeLifecycle(nodeID string) func() {
	mh.lifecycleMu.Lock()
	if mh.lifecycles == nil {
		mh.lifecycles = make(map[string]*nodeLifecycle)
	}
	lifecycle := mh.lifecycles[nodeID]
	if lifecycle == nil {
		lifecycle = &nodeLifecycle{}
		mh.lifecycles[nodeID] = lifecycle
	}
	lifecycle.users++
	mh.lifecycleMu.Unlock()

	lifecycle.Lock()
	return func() {
		lifecycle.Unlock()
		mh.lifecycleMu.Lock()
		lifecycle.users--
		if lifecycle.users == 0 {
			delete(mh.lifecycles, nodeID)
		}
		mh.lifecycleMu.Unlock()
	}
}

// initServerEntries register handler func
func (mh *messageHandler) initServerEntries() {
	mux.Entry(mux.NewPattern("*").Op("*"), mh.HandleMessage)
}

// HandleMessage handle all the request from node
func (mh *messageHandler) HandleMessage(container *mux.MessageContainer, writer mux.ResponseWriter) {
	nodeID := container.Header.Get("node_id")
	projectID := container.Header.Get("project_id")

	// validate message
	if container.Message == nil {
		klog.Errorf("The message is nil for node: %s", nodeID)
		return
	}

	klog.V(4).Infof("[messageHandler]get msg from node(%s): %+v", nodeID, container.Message)

	// dispatch upstream message
	mh.MessageDispatcher.DispatchUpstream(container.Message, &model.HubInfo{ProjectID: projectID, NodeID: nodeID, CloudID: mh.SessionManager.GetCloudID()})
}

// HandleConnection is called by viaduct before starting the transport reader.
func (mh *messageHandler) HandleConnection(connection conn.Connection) {
	headers := connection.ConnectionState().Headers
	nodeID, projectID := headers.Get("node_id"), headers.Get("project_id")
	nodeInfo := &model.HubInfo{ProjectID: projectID, NodeID: nodeID, CloudID: mh.SessionManager.GetCloudID()}

	// A connection owns its queues in both modes; replacing it can never
	// shut down the new connection's queues.
	keepaliveInterval := time.Duration(mh.KeepaliveInterval) * time.Second
	nodeSession := session.NewNodeSession(nodeID, projectID, nodeInfo.CloudID, connection,
		keepaliveInterval, common.InitNodeMessagePool(nodeID), mh.reliableClient)
	if mh.certificateSync != nil {
		nodeSession.WithCertificateSync(mh.certificateSync, mh.certificateRate)
	}

	readFailed := make(chan struct{})
	// Each transport has one serving loop and returns after invoking this callback.
	onReadTransportErr := func(nodeID, projectID string) {
		klog.Errorf("projectID %s node %s read message err", projectID, nodeID)
		close(readFailed)
		nodeSession.OnReadTransportErr()
	}
	// Bind the callback to this connection before either server calls
	// ServeConn. The ID-only server callback cannot distinguish reconnects,
	// and reading another connection's mutable state would race its reader.
	switch transport := connection.(type) {
	case *conn.WSConnection:
		transport.OnReadTransportErr = onReadTransportErr
	case *conn.QuicConnection:
		transport.OnReadTransportErr = onReadTransportErr
	}

	go mh.serveSession(nodeInfo, connection, nodeSession, readFailed)
}

func (mh *messageHandler) serveSession(nodeInfo *model.HubInfo, connection conn.Connection, nodeSession sessionmanager.NodeSession, readFailed <-chan struct{}) {
	nodeID := nodeInfo.NodeID
	unlock := mh.lockNodeLifecycle(nodeID)
	select {
	case <-readFailed:
		// The reader stopped before this goroutine could admit the session.
		unlock()
		return
	default:
	}
	if mh.SessionManager.ReachLimit() {
		// Replacing an existing opt-in session does not consume another slot.
		if _, replacing := mh.SessionManager.GetSession(nodeID); mh.certificateSync == nil || !replacing {
			unlock()
			klog.Errorf("Fail to serve node %s, reach node limit", nodeID)
			nodeSession.Terminating()
			return
		}
	}

	// Make the queues discoverable before publishing: the connect event can
	// cause EdgeController to start dispatching snapshots for this node.
	mh.SessionManager.AddSession(nodeSession)
	if err := mh.OnEdgeNodeConnect(nodeInfo, connection); err != nil {
		klog.Errorf("publish connect event for node %s, err %v", nodeID, err)
		if mh.certificateSync == nil {
			mh.SessionManager.DeleteSession(nodeSession)
			unlock()
			nodeSession.Terminating()
			return
		}
	}
	unlock()

	klog.Infof("edge node %s for project %s connected", nodeID, nodeInfo.ProjectID)
	nodeSession.Start()
	klog.Infof("edge node %s for project %s disconnected", nodeID, nodeInfo.ProjectID)

	// Keep removal and publication ordered relative to a same-node
	// replacement. An old connection cannot publish after a successor.
	unlock = mh.lockNodeLifecycle(nodeID)
	defer unlock()
	if mh.SessionManager.DeleteSession(nodeSession) {
		mh.OnEdgeNodeDisconnect(nodeInfo, connection)
	}
}

func (mh *messageHandler) OnEdgeNodeConnect(info *model.HubInfo, connection conn.Connection) error {
	err := mh.MessageDispatcher.Publish(common.ConstructConnectMessage(info, true))
	if err != nil {
		common.NotifyEventQueueError(connection, info.NodeID)
		return err
	}

	return nil
}

func (mh *messageHandler) OnEdgeNodeDisconnect(info *model.HubInfo, connection conn.Connection) {
	err := mh.MessageDispatcher.Publish(common.ConstructConnectMessage(info, false))
	if err != nil {
		klog.Errorf("fail to publish node disconnect event for node %s, reason %s", info.NodeID, err.Error())
	}
}
