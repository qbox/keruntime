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
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/klog/v2"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/model"
	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/dispatcher"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/nodeconnection"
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
}

func NewMessageHandler(
	KeepaliveInterval int,
	manager *sessionmanager.SessionManager,
	reliableClient reliableclient.Interface,
	dispatcher dispatcher.MessageDispatcher,
	certificateSync *certsync.Controller,
	certificateRate, certificateRepairRate, certificateRevokeRate *rate.Limiter,
	certificateAccess func(conn.ConnectionState, string) session.CertificateAccess,
	enqueueNodeConnection func(nodeconnection.Event),
	legacyBroadcast *session.LegacyBroadcastConfig, workloadPods corelisters.PodLister) Handler {
	messageHandler := &messageHandler{
		KeepaliveInterval:     KeepaliveInterval,
		SessionManager:        manager,
		MessageDispatcher:     dispatcher,
		reliableClient:        reliableClient,
		certificateSync:       certificateSync,
		certificateRate:       certificateRate,
		certificateRepairRate: certificateRepairRate,
		certificateRevokeRate: certificateRevokeRate,
		certificateAccess:     certificateAccess,
		enqueueNodeConnection: enqueueNodeConnection,
		pointLookup:           dispatcher.CheckpointStore(),
		workloadPods:          workloadPods,
		legacyBroadcast:       legacyBroadcast,
	}

	// init handler that process upstream message
	messageHandler.initServerEntries()

	return messageHandler
}

type messageHandler struct {
	workloadPods      corelisters.PodLister
	KeepaliveInterval int

	// SessionManager
	SessionManager *sessionmanager.SessionManager

	// MessageDispatcher
	MessageDispatcher dispatcher.MessageDispatcher

	// reliableClient
	reliableClient                                                reliableclient.Interface
	pointLookup                                                   *checkpoint.Store
	certificateSync                                               *certsync.Controller
	legacyBroadcast                                               *session.LegacyBroadcastConfig
	certificateRate, certificateRepairRate, certificateRevokeRate *rate.Limiter
	certificateAccess                                             func(conn.ConnectionState, string) session.CertificateAccess

	enqueueNodeConnection func(nodeconnection.Event)

	lifecycleMu sync.Mutex
	lifecycles  map[string]*nodeLifecycle
}

type nodeLifecycle struct {
	sync.Mutex
	users int // guarded by lifecycleMu
}

// lockNodeLifecycle serializes membership changes and event publication for one
// node. Publication uses a dedicated queue and does not wait for the
// EdgeController dispatcher or HTTP reporting.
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
	state := connection.ConnectionState()
	nodeID, projectID := state.Headers.Get("node_id"), state.Headers.Get("project_id")
	var access session.CertificateAccess
	if mh.certificateAccess != nil {
		access = mh.certificateAccess(state, nodeID)
		if access.RejectConnection {
			// Protect pinned sessions before allocating queues or replacing the
			// current connection. Viaduct may still start its reader on the
			// closed socket, but no session or lifecycle event was published.
			monitor.DomainCertificateNodeBindingRejections.WithLabelValues("connection").Inc()
			klog.Warningf("rejecting connection for pinned node %q: client certificate could not verify its identity", nodeID)
			_ = connection.Close()
			return
		}
	}
	nodeInfo := &model.HubInfo{ProjectID: projectID, NodeID: nodeID, CloudID: mh.SessionManager.GetCloudID()}

	// A connection owns its queues in both modes; replacing it can never
	// shut down the new connection's queues.
	keepaliveInterval := time.Duration(mh.KeepaliveInterval) * time.Second
	nodeSession := session.NewNodeSession(nodeID, projectID, nodeInfo.CloudID, connection,
		keepaliveInterval, common.InitNodeMessagePool(nodeID), mh.reliableClient)
	nodeSession.WithCheckpointStore(mh.pointLookup)
	if hubconfig.Config.PrioritizeRootCAQueryReplies {
		nodeSession.WithRootCAQueryPriority(hubconfig.Config.ObjectSyncNamespace)
	}
	nodeSession.WithWorkloadPods(mh.workloadPods)
	nodeSession.WithLegacyBroadcastJournal(mh.legacyBroadcast)
	if mh.certificateSync != nil {
		nodeSession.WithCertificateSync(mh.certificateSync, mh.certificateRate, mh.certificateRepairRate, mh.certificateRevokeRate)
		nodeSession.SetCertificateAccess(access)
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
	default:
		klog.Warningf("rejecting connection for node %q: unsupported CloudHub transport %T", nodeID, connection)
		nodeSession.Terminating()
		return
	}

	go mh.serveSession(nodeInfo, nodeSession, readFailed)
}

func (mh *messageHandler) serveSession(nodeInfo *model.HubInfo, nodeSession sessionmanager.NodeSession, readFailed <-chan struct{}) {
	nodeID := nodeInfo.NodeID
	unlock := mh.lockNodeLifecycle(nodeID)
	select {
	case <-readFailed:
		// The reader stopped before this goroutine could admit the session.
		unlock()
		return
	default:
	}
	// Make the queues discoverable before publishing: the connect event can
	// cause EdgeController to start dispatching snapshots for this node.
	if !mh.SessionManager.AddSession(nodeSession) {
		unlock()
		klog.Errorf("Fail to serve node %s, reach node limit", nodeID)
		nodeSession.Terminating()
		return
	}
	mh.reportNodeConnection(nodeInfo, true)
	unlock()

	klog.Infof("edge node %s for project %s connected", nodeID, nodeInfo.ProjectID)
	nodeSession.Start()
	klog.Infof("edge node %s for project %s disconnected", nodeID, nodeInfo.ProjectID)

	// Keep removal and publication ordered relative to a same-node
	// replacement. An old connection cannot publish after a successor.
	unlock = mh.lockNodeLifecycle(nodeID)
	defer unlock()
	if mh.SessionManager.DeleteSession(nodeSession) {
		mh.reportNodeConnection(nodeInfo, false)
	}
}

func (mh *messageHandler) reportNodeConnection(info *model.HubInfo, connected bool) {
	if mh.enqueueNodeConnection != nil {
		mh.enqueueNodeConnection(nodeconnection.Event{NodeID: info.NodeID, Message: *common.ConstructConnectMessage(info, connected)})
	}
}
