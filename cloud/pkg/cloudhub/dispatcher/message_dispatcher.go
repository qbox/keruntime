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

package dispatcher

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/klog/v2"

	beehivecontext "github.com/kubeedge/beehive/pkg/core/context"
	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/checkpoint"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/messagelayer"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/monitor"
	edgeconstants "github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/kubeedge/cloud/pkg/sessionmanager"
	"github.com/kubeedge/kubeedge/cloud/pkg/synccontroller"
	commonconst "github.com/kubeedge/kubeedge/common/constants"
	v2 "github.com/kubeedge/kubeedge/edge/pkg/metamanager/dao/v2"
	"github.com/kubeedge/kubeedge/pkg/apis/reliablesyncs/v1alpha1"
	reliableclient "github.com/kubeedge/kubeedge/pkg/client/clientset/versioned"
	synclisters "github.com/kubeedge/kubeedge/pkg/client/listers/reliablesyncs/v1alpha1"
	"github.com/kubeedge/kubeedge/pkg/metaserver"
	"github.com/kubeedge/kubeedge/pkg/metaserver/util"
)

// There are two `AcknowledgeMode` for message that send to edge node
// ------------------------------------------------------------------
// ACK mode: In this mode, the edge node MUST send acknowledgement to
// the CloudHub for the messages it receive after successfully process.
// After metaManger successfully stores the message in the edge node,
// an acknowledgement will be sent to the CloudHub to inform that the
// message was successfully processed. If the connection lost before edge
// node sends acknowledgement for the message, the server will assume the
// message has not been processed successfully and will resend the message
// to the edge node until CloudHub receive the acknowledgement message.
// ------------------------------------------------------------------
// NO-ACK mode: In this mode, edge node does not send acknowledgement
// to the CloudHub for the messages it receives. The CloudHub will
// assume the edge node has received the message and is successfully
// processed. This acknowledgment mode can cause messages being transmitted
// to the edge node to get dropped. But this mode usually is used when
// send response message for request from the edge, so if the edge node
// do not receive the message, it will issue a new request and try again.
// ------------------------------------------------------------------

// MessageDispatcher is responsible for the dispatch of upstream messages
// (edge ​​to cloud) and downstream messages (cloud to edge)
type MessageDispatcher interface {
	CheckpointStore() *checkpoint.Store

	// DispatchDownstream continuously reads the messages from cloudHub module,
	// and according to the content of the message, the message is dispatched
	// to the message queue of each edge node.
	DispatchDownstream()

	// DispatchUpstream dispatch messages sent from edge nodes to the cloud,
	// such as node status messages, pod status messages, etc.
	DispatchUpstream(message *beehivemodel.Message, info *model.HubInfo)
}

type messageDispatcher struct {
	// SessionManager
	SessionManager *sessionmanager.SessionManager

	// objectSync client for interacting with Kubernetes API servers.
	reliableClient reliableclient.Interface

	// objectSyncLister can list/get objectSync from the shared informer's store
	objectSyncLister             synclisters.ObjectSyncLister
	objectSyncNamespace          string
	checkpointStore              *checkpoint.Store
	prioritizeRootCAQueryReplies bool

	// clusterObjectSyncLister can list/get clusterObjectSync from the shared informer's store
	clusterObjectSyncLister synclisters.ClusterObjectSyncLister
}

type OnDemandOption func(*messageDispatcher)

func WithRootCAQueryPriority(enabled bool) OnDemandOption {
	return func(d *messageDispatcher) { d.prioritizeRootCAQueryReplies = enabled }
}

// NewOnDemandMessageDispatcher leaves reliable point requests to the owning
// session's ACK worker, not the shared downstream dispatch loop.
func NewOnDemandMessageDispatcher(sm *sessionmanager.SessionManager, store *checkpoint.Store, namespace string, opts ...OnDemandOption) MessageDispatcher {
	if store == nil || namespace == "" {
		panic("on-demand dispatcher requires a checkpoint store and namespace")
	}
	d := &messageDispatcher{SessionManager: sm, checkpointStore: store, objectSyncNamespace: namespace}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

func (md *messageDispatcher) CheckpointStore() *checkpoint.Store {
	return md.checkpointStore
}

// NewMessageDispatcher initializes a new MessageDispatcher
func NewMessageDispatcher(
	sessionManager *sessionmanager.SessionManager,
	objectSyncLister synclisters.ObjectSyncLister,
	clusterObjectSyncLister synclisters.ClusterObjectSyncLister,
	reliableClient reliableclient.Interface, objectSyncNamespace ...string) MessageDispatcher {
	d := &messageDispatcher{
		objectSyncLister:        objectSyncLister,
		clusterObjectSyncLister: clusterObjectSyncLister,
		reliableClient:          reliableClient,
		SessionManager:          sessionManager,
	}
	if len(objectSyncNamespace) != 0 {
		d.objectSyncNamespace = objectSyncNamespace[0]
	}
	return d
}

func (md *messageDispatcher) DispatchDownstream() {
	for {
		select {
		case <-beehivecontext.Done():
			klog.Warning("DispatchDownstream loop stopped")
			return

		default:
			msg, err := beehivecontext.Receive(model.SrcCloudHub)
			if err != nil {
				klog.Errorf("receive message failed %v", err)
				continue
			}

			klog.V(4).Infof("[DispatchDownstream] dispatch Message to edge: %+v", msg)

			md.dispatchDownstreamMessage(&msg)
		}
	}
}

func (md *messageDispatcher) dispatchDownstreamMessage(msg *beehivemodel.Message) {
	nodeID, err := GetNodeID(msg)
	if nodeID == "" || err != nil {
		klog.Warningf("node id is not found in the message: %+v", msg)
		return
	}

	if !model.IsToEdge(msg) {
		klog.Warningf("skip message %s not addressed to edge node %s", msg.GetID(), nodeID)
		return
	}

	// Use one session lookup for both local ownership and the pool. If it
	// disconnects after the lookup, its pool shuts down; never create a pool
	// for a node without a session to consume it.
	nodeSession, connected := md.SessionManager.GetSession(nodeID)
	if !connected || !md.SessionManager.IsCloudSelf(nodeSession.GetNodeConnectedCloudID()) {
		klog.Warningf("node %s is not connected to this cloud", nodeID)
		return
	}

	pool := nodeSession.GetNodeMessagePool()
	md.enqueueDownstreamMessage(nodeID, pool, msg)
}

func (md *messageDispatcher) enqueueDownstreamMessage(nodeID string, pool *common.NodeMessagePool, msg *beehivemodel.Message) {
	if noAckRequired(msg) {
		md.enqueueNoAckMessage(pool, msg)
		return
	}
	if !md.withinReliableScope(msg) {
		klog.V(2).InfoS("Skipping reliable message outside ObjectSync scope", "node", nodeID, "resource", msg.GetResource(), "scope", md.objectSyncNamespace)
		return
	}
	// These are synchronous RPC responses. Do not merge two parent IDs or
	// replace an asynchronous ConfigMap update in the UID-keyed ACK store.
	if pool.OrderedRootCA && md.isRootCAQueryReply(nodeID, msg) {
		md.enqueueNoAckMessage(pool, msg)
		monitor.ObjectSyncDeliveryEvents.WithLabelValues("root_ca_query_reply").Inc()
		return
	}
	if pool.LegacyCertificateQueryReply != nil && pool.LegacyCertificateQueryReply(msg) {
		md.enqueueNoAckMessage(pool, msg)
		return
	}
	md.enqueueAckMessage(nodeID, pool, msg)
}

func (md *messageDispatcher) isRootCAQueryReply(nodeID string, msg *beehivemodel.Message) bool {
	if !md.prioritizeRootCAQueryReplies || md.checkpointStore == nil || msg.GetParentID() == "" ||
		msg.GetOperation() != beehivemodel.ResponseOperation || msg.GetSource() != modules.EdgeControllerModuleName || msg.GetGroup() != edgeconstants.GroupResource {
		return false
	}
	cm, ok := msg.GetContent().(*corev1.ConfigMap)
	if !ok || cm == nil || cm.Namespace != md.objectSyncNamespace || cm.Name != "kube-root-ca.crt" ||
		cm.UID == "" || cm.ResourceVersion != msg.GetResourceVersion() {
		return false
	}
	if version, err := checkpoint.ParseVersion(cm.ResourceVersion); err != nil || version == 0 {
		return false
	}
	resource, err := messagelayer.BuildResource(nodeID, cm.Namespace, beehivemodel.ResourceTypeConfigmap, cm.Name)
	return err == nil && msg.GetResource() == resource
}

// Never route a reliable namespaced message against an informer that cannot
// know whether its ObjectSync already exists. This also guards force-insert,
// delete and response operations before their ACK path can persist state.
func (md *messageDispatcher) withinReliableScope(msg *beehivemodel.Message) bool {
	if md.objectSyncNamespace == "" {
		return true
	}
	ns, err := messagelayer.GetNamespace(*msg)
	return err == nil && (ns == md.objectSyncNamespace || ns == v2.NullNamespace ||
		(md.checkpointStore != nil && md.checkpointStore.AllowsAdditionalNamespace(ns)))
}

func (md *messageDispatcher) DispatchUpstream(message *beehivemodel.Message, info *model.HubInfo) {
	switch {
	case message.GetOperation() == model.OpKeepalive:
		klog.V(4).Infof("Keepalive message received from node: %s", info.NodeID)

		err := md.SessionManager.KeepAliveMessage(info.NodeID)
		if err != nil {
			klog.Errorf("node %s receive keep alive message err: %v", info.NodeID, err)
		}

	case common.IsVolumeResource(message.GetResource()):
		beehivecontext.SendResp(*message)

	case message.GetOperation() == beehivemodel.ResponseOperation:
		err := md.SessionManager.ReceiveMessageAck(info.NodeID, message.Header.ParentID)
		if err != nil {
			klog.Errorf("node %s receive message ack err: %v", info.NodeID, err)
		}

	case message.GetOperation() == beehivemodel.ResponseErrorOperation:
		klog.Errorf("node %s receive message %s error response: %v", info.NodeID, message.GetID(), message.GetContent())

	case message.GetOperation() == beehivemodel.UploadOperation && message.GetGroup() == modules.UserGroup:
		message.Router.Resource = fmt.Sprintf("node/%s/%s", info.NodeID, message.Router.Resource)
		beehivecontext.Send(modules.RouterModuleName, *message)

	default:
		message.SetResourceOperation(fmt.Sprintf("node/%s/%s", info.NodeID, message.GetResource()), message.GetOperation())
		if model.IsFromEdge(message) {
			md.Publish(message)
		}
	}
}

func (md *messageDispatcher) enqueueNoAckMessage(nodeMessagePool *common.NodeMessagePool, msg *beehivemodel.Message) {
	messageKey, _ := common.NoAckMessageKeyFunc(msg)
	if err := nodeMessagePool.NoAckMessageStore.Add(msg); err != nil {
		klog.Errorf("failed to add msg: %v", err)
		return
	}
	nodeMessagePool.NoAckMessageQueue.Add(messageKey)
}

func (md *messageDispatcher) enqueueAckMessage(nodeID string, nodeMessagePool *common.NodeMessagePool, msg *beehivemodel.Message) {
	// Message that require ack MUST have resource version.
	if msg.GetResourceVersion() == "" && !isDeleteMessage(msg) {
		return
	}

	nodeQueue := nodeMessagePool.AckMessageQueue
	nodeStore := nodeMessagePool.AckMessageStore

	messageKey, err := common.AckMessageKeyFunc(msg)
	if err != nil {
		klog.Errorf("fail to get key for message: %s, err: %v", msg.String(), err)
		return
	}

	unlock := nodeMessagePool.LockAckMessages()
	defer unlock()
	shouldEnqueue := false
	defer func() {
		if shouldEnqueue {
			if err := nodeStore.Add(msg); err != nil {
				klog.Errorf("fail to add message %v nodeStore, err: %v", msg, err)
				return
			}
			nodeQueue.Add(messageKey)
		}
	}()

	if md.checkpointStore != nil {
		item, exists, _ := nodeStore.GetByKey(messageKey)
		if exists && !isDeleteMessage(msg) {
			previous := item.(*beehivemodel.Message)
			if isDeleteMessage(previous) {
				return
			}
			if msg.GetOperation() == beehivemodel.UpdateOperation {
				incoming, inErr := checkpoint.ParseVersion(msg.GetResourceVersion())
				queued, queuedErr := checkpoint.ParseVersion(previous.GetResourceVersion())
				if inErr == nil && queuedErr == nil && incoming <= queued {
					return
				}
			}
		}
		shouldEnqueue = true
		return
	}

	// If the message operation is delete, force to sync the resource message
	// If the message operation is response, force to sync the resource message,
	// since the edgeCore requests it.
	if isDeleteMessage(msg) || msg.GetOperation() == beehivemodel.ResponseOperation || msg.GetOperation() == beehivemodel.InsertOperation {
		shouldEnqueue = true
		return
	}

	item, exist, _ := nodeStore.GetByKey(messageKey)
	if exist {
		msgInStore := item.(*beehivemodel.Message)
		if isDeleteMessage(msgInStore) ||
			synccontroller.CompareResourceVersion(msg.GetResourceVersion(), msgInStore.GetResourceVersion()) <= 0 {
			// If the message resource version is older than the message in store or the operation
			// for the message in store is delete, The message will be discarded directly.
			return
		}
		shouldEnqueue = true
		return
	}

	// If the message doesn't exist in the store, then compare it with
	// the version stored in the objectSync or clusterObjectSync.
	resourceNamespace, _ := messagelayer.GetNamespace(*msg)
	if resourceNamespace == v2.NullNamespace {
		shouldEnqueue = md.enqueueNonNamespacedResource(nodeID, msg)
	} else {
		shouldEnqueue = md.enqueueNamespacedResource(nodeID, msg)
	}
}

func (md *messageDispatcher) enqueueNonNamespacedResource(nodeID string, msg *beehivemodel.Message) bool {
	resourceName, _ := messagelayer.GetResourceName(*msg)
	resourceUID, err := common.GetMessageUID(*msg)
	if err != nil {
		klog.Errorf("fail to get message UID for message: %s", msg.Header.ID)
		return false
	}

	clusterObjectSyncName := synccontroller.BuildObjectSyncName(nodeID, resourceUID)
	clusterObjectSync, err := md.clusterObjectSyncLister.Get(clusterObjectSyncName)

	switch {
	case err == nil && clusterObjectSync.Status.ObjectResourceVersion != "":
		if synccontroller.CompareResourceVersion(msg.GetResourceVersion(), clusterObjectSync.Status.ObjectResourceVersion) > 0 {
			return true
		}

	case err != nil && apierrors.IsNotFound(err):
		// If clusterObjectSync is not exist, this indicates that the message is coming
		// for the first time, We create clusterObjectSync for the resource directly.

		clusterObjectSync := &v1alpha1.ClusterObjectSync{
			ObjectMeta: metav1.ObjectMeta{
				Name: clusterObjectSyncName,
			},
			Spec: v1alpha1.ObjectSyncSpec{
				ObjectAPIVersion: util.GetMessageAPIVersion(msg),
				ObjectKind:       util.GetMessageResourceType(msg),
				ObjectName:       resourceName,
			},
		}

		clusterObjectSync, err := md.reliableClient.
			ReliablesyncsV1alpha1().
			ClusterObjectSyncs().
			Create(context.Background(), clusterObjectSync, metav1.CreateOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to create clusterObjectSync",
				"clusterObjectSyncName", clusterObjectSyncName,
				"resourceName", resourceName)
			return false
		}

		clusterObjectSync.Status.ObjectResourceVersion = "0"
		_, err = md.reliableClient.
			ReliablesyncsV1alpha1().
			ClusterObjectSyncs().
			UpdateStatus(context.Background(), clusterObjectSync, metav1.UpdateOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to update clusterObjectSync",
				"clusterObjectSyncName", clusterObjectSyncName,
				"resourceName", resourceName)
			return false
		}

		return true

	case err != nil:
		klog.Errorf("failed to get clusterObjectSync %s: %v", clusterObjectSyncName, err)
	}

	return false
}

func (md *messageDispatcher) enqueueNamespacedResource(nodeID string, msg *beehivemodel.Message) bool {
	resourceNamespace, _ := messagelayer.GetNamespace(*msg)
	resourceName, _ := messagelayer.GetResourceName(*msg)
	resourceUID, err := common.GetMessageUID(*msg)
	if err != nil {
		klog.Errorf("fail to get message UID for message: %s", msg.Header.ID)
		return false
	}

	objectSyncName := synccontroller.BuildObjectSyncName(nodeID, resourceUID)
	objectSync, err := md.objectSyncLister.ObjectSyncs(resourceNamespace).Get(objectSyncName)

	switch {
	case err == nil && objectSync.Status.ObjectResourceVersion != "":
		if synccontroller.CompareResourceVersion(msg.GetResourceVersion(), objectSync.Status.ObjectResourceVersion) > 0 {
			return true
		}

	case err != nil && apierrors.IsNotFound(err):
		// If objectSync is not exist, this indicates that the message is coming
		// for the first time, We create objectSync for the resource directly.

		objectSync := &v1alpha1.ObjectSync{
			ObjectMeta: metav1.ObjectMeta{
				Name:      objectSyncName,
				Namespace: resourceNamespace,
			},
			Spec: v1alpha1.ObjectSyncSpec{
				ObjectAPIVersion: util.GetMessageAPIVersion(msg),
				ObjectKind:       util.GetMessageResourceType(msg),
				ObjectName:       resourceName,
			},
		}

		objectSyncStatus, err := md.reliableClient.
			ReliablesyncsV1alpha1().
			ObjectSyncs(resourceNamespace).
			Create(context.Background(), objectSync, metav1.CreateOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to create objectSync",
				"objectSyncName", objectSyncName,
				"resourceNamespace", resourceNamespace,
				"resourceName", resourceName)
			return false
		}

		objectSyncStatus.Status.ObjectResourceVersion = "0"
		_, err = md.reliableClient.
			ReliablesyncsV1alpha1().
			ObjectSyncs(resourceNamespace).
			UpdateStatus(context.Background(), objectSyncStatus, metav1.UpdateOptions{})
		if err != nil {
			klog.ErrorS(err, "Failed to update objectSync",
				"objectSyncName", objectSyncName,
				"resourceNamespace", resourceNamespace,
				"resourceName", resourceName)
			return false
		}

		return true

	case err != nil:
		klog.Errorf("failed to get ObjectSync %s/%s: %v", resourceNamespace, objectSyncName, err)
	}

	return false
}

func isDeleteMessage(msg *beehivemodel.Message) bool {
	if msg.GetOperation() == beehivemodel.DeleteOperation {
		return true
	}
	deletionTimestamp, err := common.GetMessageDeletionTimestamp(msg)
	if err != nil {
		klog.Errorf("fail to get message DeletionTimestamp for message: %s", msg.Header.ID)
		return false
	} else if deletionTimestamp != nil {
		return true
	}

	return false
}

// GetNodeID from "beehive/pkg/core/model".Message.Router.Resource
func GetNodeID(msg *beehivemodel.Message) (string, error) {
	resource := msg.Router.Resource
	tokens := strings.Split(resource, commonconst.ResourceSep)
	numOfTokens := len(tokens)
	for i, token := range tokens {
		if token == model.ResNode && i+1 < numOfTokens && tokens[i+1] != "" {
			return tokens[i+1], nil
		}
	}

	return "", fmt.Errorf("no nodeID in Message.Router.Resource: %s", resource)
}

func noAckRequired(msg *beehivemodel.Message) bool {
	msgResource := msg.GetResource()
	switch {
	case strings.Contains(msgResource, beehivemodel.ResourceTypePodlist):
		return true
	case strings.Contains(msgResource, "membership"):
		return true
	case strings.Contains(msgResource, "twin/cloud_updated"):
		return true
	case strings.Contains(msgResource, beehivemodel.ResourceTypeServiceAccountToken):
		return true
	case isVolumeOperation(msg.GetOperation()):
		return true
	case msg.Router.Operation == metaserver.ApplicationResp:
		return true
	case msg.GetGroup() == modules.UserGroup:
		return true
	case msg.GetSource() == modules.NodeUpgradeJobControllerModuleName:
		return true
	case msg.GetOperation() == beehivemodel.ResponseOperation:
		content, ok := msg.Content.(string)
		if ok && content == commonconst.MessageSuccessfulContent {
			return true
		}
		// `error message` is not required to ack
		_, ok = msg.Content.(error)
		if ok {
			return true
		}
		fallthrough
	default:
		if msg.GetSource() == modules.EdgeControllerModuleName {
			resourceType, _ := messagelayer.GetResourceType(*msg)
			if resourceType == beehivemodel.ResourceTypeNode ||
				resourceType == beehivemodel.ResourceTypeLease ||
				resourceType == beehivemodel.ResourceTypeNodePatch ||
				resourceType == beehivemodel.ResourceTypePodPatch ||
				resourceType == beehivemodel.ResourceTypePodStatus {
				return true
			}
		}
	}
	return false
}

func isVolumeOperation(op string) bool {
	return op == commonconst.CSIOperationTypeCreateVolume ||
		op == commonconst.CSIOperationTypeDeleteVolume ||
		op == commonconst.CSIOperationTypeControllerPublishVolume ||
		op == commonconst.CSIOperationTypeControllerUnpublishVolume
}

func (md *messageDispatcher) Publish(msg *beehivemodel.Message) {
	switch {
	case msg.GetSource() == metaserver.MetaServerSource:
		beehivecontext.Send(modules.DynamicControllerModuleName, *msg)
	case msg.GetSource() == model.ResTwin:
		beehivecontext.SendToGroup(modules.DeviceControllerModuleGroup, *msg)
	default:
		beehivecontext.SendToGroup(modules.EdgeControllerGroupName, *msg)
	}
}
