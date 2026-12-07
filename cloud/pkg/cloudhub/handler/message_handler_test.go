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
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/gorilla/websocket"
	"github.com/lucas-clemente/quic-go"

	beehivemodel "github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/nodeconnection"
	"github.com/kubeedge/kubeedge/cloud/pkg/sessionmanager"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/cloudcore/v1alpha1"
	"github.com/kubeedge/viaduct/pkg/api"
	"github.com/kubeedge/viaduct/pkg/conn"
	mockconn "github.com/kubeedge/viaduct/pkg/conn/testing"
	"github.com/kubeedge/viaduct/pkg/lane"
)

const testNode = "test-edge"

func newTestHandler(certificateSync bool, publish func(string)) *messageHandler {
	mh := &messageHandler{
		KeepaliveInterval:     60,
		SessionManager:        sessionmanager.NewSessionManager(v1alpha1.NewDefaultCloudCoreConfig().Modules),
		enqueueNodeConnection: func(event nodeconnection.Event) { publish(event.Message.GetOperation()) },
	}
	if certificateSync {
		mh.certificateSync = &certsync.Controller{}
	}
	return mh
}

func dialTestWS(t *testing.T, mh *messageHandler, nodeID string) (client *websocket.Conn, startRead func(), readDone <-chan struct{}) {
	t.Helper()
	start := make(chan struct{})
	done := make(chan struct{})
	registered := make(chan struct{})
	var startOnce sync.Once
	startRead = func() { startOnce.Do(func() { close(start) }) }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{}
		raw, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		connection := conn.NewWSConn(&conn.ConnectionOptions{
			Base:      raw,
			ConnUse:   api.UseTypeMessage,
			AutoRoute: true,
			State:     &conn.ConnectionState{State: api.StatConnected, Headers: r.Header.Clone()},
		})
		mh.HandleConnection(connection)
		if onReadErr := connection.OnReadTransportErr; onReadErr != nil {
			connection.OnReadTransportErr = func(nodeID, projectID string) {
				onReadErr(nodeID, projectID)
				close(done)
			}
		}
		close(registered)
		<-start
		connection.ServeConn()
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(startRead)
	headers := http.Header{}
	headers.Set("node_id", nodeID)
	headers.Set("project_id", "test-project")
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), headers)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	waitSignal(t, registered)
	return client, startRead, done
}

func waitSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for connection transition")
	}
}

func expectEvent(t *testing.T, events <-chan string, want string) {
	t.Helper()
	select {
	case got := <-events:
		if got != want {
			t.Fatalf("received event %q; want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for event %q", want)
	}
}

func TestReadFailureOrdersLifecyclePublication(t *testing.T) {
	connectEntered := make(chan struct{})
	allowConnect := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(allowConnect) }) }
	t.Cleanup(release)
	events := make(chan string, 4)
	mh := newTestHandler(true, func(event string) {
		if event == model.OpConnect {
			close(connectEntered)
			<-allowConnect
		}
		events <- event
	})

	client, startRead, readDone := dialTestWS(t, mh, testNode)
	startRead()
	waitSignal(t, connectEntered)
	ns, exists := mh.SessionManager.GetSession(testNode)
	if !exists {
		t.Fatal("session was not registered before publishing connect")
	}
	_ = client.Close()
	waitSignal(t, readDone)
	if !ns.GetNodeMessagePool().AckMessageQueue.ShuttingDown() {
		t.Fatal("read error did not immediately stop the opted-in session")
	}
	select {
	case event := <-events:
		t.Fatalf("event %q published while connect was blocked", event)
	default:
	}
	release()
	expectEvent(t, events, model.OpConnect)
	expectEvent(t, events, model.OpDisConnect)
	if _, exists := mh.SessionManager.GetSession(testNode); exists {
		t.Fatal("stale session remains after its transport failed")
	}
}

func TestLifecycleQueueDoesNotDelaySessionReplacement(t *testing.T) {
	mh := newTestHandler(false, nil)
	q := nodeconnection.NewQueue(1)
	mh.enqueueNodeConnection = q.Add
	started := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := q.Start(ctx, 1, func(ctx context.Context, event nodeconnection.Event) {
		if event.Message.GetOperation() != model.OpConnect {
			return
		}
		close(started)
		<-ctx.Done() // Simulate reporting that cannot keep up with admission.
	})
	t.Cleanup(func() {
		cancel()
		<-done
	})
	_, startOld, _ := dialTestWS(t, mh, testNode)
	startOld()
	waitSignal(t, started)
	old, ok := mh.SessionManager.GetSession(testNode)
	if !ok {
		t.Fatal("first session not registered")
	}

	_, startNew, _ := dialTestWS(t, mh, testNode)
	startNew()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(5 * time.Second)
	for {
		if latest, ok := mh.SessionManager.GetSession(testNode); ok && latest != old &&
			old.GetNodeMessagePool().AckMessageQueue.ShuttingDown() {
			return
		}
		select {
		case <-tick.C:
		case <-deadline:
			t.Fatal("blocked reporting delayed replacement")
		}
	}
}

func TestRejectedPinnedNodeConnectionDoesNotReplaceSession(t *testing.T) {
	events := make(chan string, 4)
	mh := newTestHandler(true, func(event string) { events <- event })
	var reject int32
	mh.certificateAccess = func(conn.ConnectionState, string) session.CertificateAccess {
		if atomic.LoadInt32(&reject) != 0 {
			return session.CertificateAccess{RejectConnection: true}
		}
		return session.CertificateAccess{NodeBound: true, Check: func() session.CertificateAccessStatus {
			return session.CertificateNodeReady
		}}
	}
	client, startRead, readDone := dialTestWS(t, mh, testNode)
	startRead()
	expectEvent(t, events, model.OpConnect)
	original, ok := mh.SessionManager.GetSession(testNode)
	if !ok {
		t.Fatal("verified session was not registered")
	}

	atomic.StoreInt32(&reject, 1)
	candidate := mockconn.NewMockConnection(gomock.NewController(t))
	candidate.EXPECT().ConnectionState().Return(conn.ConnectionState{Headers: http.Header{"Node_id": {testNode}}})
	candidate.EXPECT().Close().Return(nil)
	mh.HandleConnection(candidate)
	if current, ok := mh.SessionManager.GetSession(testNode); !ok || current != original {
		t.Fatal("failed node binding replaced the verified session")
	}
	if original.GetNodeMessagePool().AckMessageQueue.ShuttingDown() {
		t.Fatal("rejected connection shut down the verified session")
	}
	select {
	case event := <-events:
		t.Fatalf("rejected connection published a lifecycle event: %s", event)
	default:
	}

	_ = client.Close()
	waitSignal(t, readDone)
	expectEvent(t, events, model.OpDisConnect)
}

type failedQUICSession struct {
	quic.Session
	closeCalls int32
}

func (*failedQUICSession) AcceptStream() (quic.Stream, error) { return nil, io.EOF }
func (*failedQUICSession) ConnectionState() quic.ConnectionState {
	return quic.ConnectionState{}
}
func (s *failedQUICSession) Close() error {
	atomic.AddInt32(&s.closeCalls, 1)
	return nil
}

type failedControlLane struct{ lane.Lane }

func (failedControlLane) ReadMessage(*beehivemodel.Message) error { return io.EOF }

func TestQUICReadFailureRemovesSessionWithoutClosingAgain(t *testing.T) {
	events := make(chan string, 4)
	mh := newTestHandler(true, func(event string) { events <- event })
	transport := &failedQUICSession{}
	headers := http.Header{}
	headers.Set("node_id", testNode)
	connection := conn.NewQuicConn(&conn.ConnectionOptions{
		Base:      transport,
		CtrlLane:  failedControlLane{},
		ConnUse:   api.UseTypeShare,
		AutoRoute: true,
		State:     &conn.ConnectionState{State: api.StatConnected, Headers: headers},
	})
	mh.HandleConnection(connection)
	expectEvent(t, events, model.OpConnect)
	connection.ServeConn()
	expectEvent(t, events, model.OpDisConnect)
	if _, exists := mh.SessionManager.GetSession(testNode); exists {
		t.Fatal("QUIC transport failure left the session active")
	}
	if got := atomic.LoadInt32(&transport.closeCalls); got != 1 {
		t.Fatalf("QUIC transport was closed %d times; want only the transport's own close", got)
	}
}

func TestReplacementAtNodeLimitKeepsNewSession(t *testing.T) {
	for _, tc := range []struct {
		name         string
		certificates bool
	}{
		{name: "legacy"},
		{name: "certificate sync", certificates: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			events := make(chan string, 4)
			mh := newTestHandler(tc.certificates, func(event string) { events <- event })
			mh.SessionManager.NodeLimit = 1
			_, startOldReader, oldReadDone := dialTestWS(t, mh, testNode)
			expectEvent(t, events, model.OpConnect)
			old, _ := mh.SessionManager.GetSession(testNode)

			other, _, _ := dialTestWS(t, mh, "another-node")
			if err := other.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := other.ReadMessage(); err == nil {
				t.Fatal("new node was not rejected at the node limit")
			} else if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				t.Fatal("new node's transport was not closed at the node limit")
			}
			if _, admitted := mh.SessionManager.GetSession("another-node"); admitted {
				t.Fatal("new node was registered at the node limit")
			}

			client, startNewReader, newReadDone := dialTestWS(t, mh, testNode)
			expectEvent(t, events, model.OpConnect)
			startNewReader()
			// A new session must not inherit a queue the old transport can shut
			// down. In on-demand mode this also means no replay of that pool.
			current, exists := mh.SessionManager.GetSession(testNode)
			if !exists || current == old || current.GetNodeMessagePool() == old.GetNodeMessagePool() {
				t.Fatal("replacement did not register with an independent message pool")
			}

			// Deliver the first connection's error only after replacement.
			startOldReader()
			waitSignal(t, oldReadDone)
			if got, _ := mh.SessionManager.GetSession(testNode); got != current || current.GetNodeMessagePool().AckMessageQueue.ShuttingDown() {
				t.Fatal("old transport terminated the replacement")
			}
			select {
			case event := <-events:
				t.Fatalf("old transport published stale event %q", event)
			default:
			}
			_ = client.Close()
			waitSignal(t, newReadDone)
			expectEvent(t, events, model.OpDisConnect)
		})
	}
}
