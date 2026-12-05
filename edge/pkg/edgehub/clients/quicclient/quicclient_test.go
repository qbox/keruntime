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

package quicclient

import (
	"crypto/tls"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/lucas-clemente/quic-go"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/edge/pkg/common/util"
	"github.com/kubeedge/viaduct/pkg/api"
	"github.com/kubeedge/viaduct/pkg/comm"
	"github.com/kubeedge/viaduct/pkg/lane"
	"github.com/kubeedge/viaduct/pkg/smgr"
)

func TestQUICClientReceivesAndUnblocksOnDisconnect(t *testing.T) {
	dir := t.TempDir()
	if err := util.GenerateTestCertificate(dir+string(filepath.Separator), "edge", "edge"); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "edge.crt"), filepath.Join(dir, "edge.key")
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := quic.ListenAddr(net.JoinHostPort("127.0.0.1", "0"), &tls.Config{
		Certificates: []tls.Certificate{cert},
	}, &quic.Config{HandshakeTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	accepted := make(chan quic.Session, 1)
	serverErr := make(chan error, 1)
	go func() {
		session, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		accepted <- session
		stream, err := session.AcceptStream()
		if err != nil {
			serverErr <- err
			return
		}
		_ = stream.SetDeadline(time.Now().Add(5 * time.Second))
		control := lane.NewLane(api.ProtocolTypeQuic, stream)
		var req model.Message
		if err := control.ReadMessage(&req); err != nil {
			serverErr <- err
			return
		}
		if err := control.WriteMessage(req.NewRespByMessage(&req, comm.RespTypeAck)); err != nil {
			serverErr <- err
			return
		}
		server := smgr.Session{Sess: session}
		in, err := server.AcceptStream()
		if err != nil {
			serverErr <- err
			return
		}
		_ = in.Stream.SetReadDeadline(time.Now().Add(5 * time.Second))
		var registration model.Message
		if err := lane.NewLane(api.ProtocolTypeQuic, in.Stream).ReadMessage(&registration); err != nil {
			serverErr <- err
			return
		}
		content, err := registration.GetContentData()
		if err != nil || string(content) != "register node" {
			t.Errorf("unexpected upstream content: %q, %v", content, err)
		}
		out, err := server.OpenStreamSync(api.UseTypeMessage)
		if err != nil {
			serverErr <- err
			return
		}
		_ = out.Stream.SetWriteDeadline(time.Now().Add(5 * time.Second))
		serverErr <- lane.NewLane(api.ProtocolTypeQuic, out.Stream).WriteMessage(model.NewMessage("").FillBody("node registered"))
	}()

	client := NewQuicClient(&QuicConfig{
		Addr: listener.Addr().String(), CaFilePath: certPath, CertFilePath: certPath, KeyFilePath: keyPath,
		HandshakeTimeout: 5 * time.Second, NodeID: "edge-node", ProjectID: "test",
	})
	if err := client.Init(); err != nil {
		t.Fatal(err)
	}
	defer client.UnInit()
	if err := client.Send(*model.NewMessage("").FillBody("register node")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-serverErr:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not send downstream")
	}

	read := make(chan error, 1)
	go func() {
		message, err := client.Receive()
		if err == nil {
			content, decodeErr := message.GetContentData()
			if decodeErr != nil || string(content) != "node registered" {
				t.Errorf("unexpected downstream content: %q, %v", content, decodeErr)
			}
		}
		read <- err
	}()
	select {
	case err := <-read:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connected QUIC client never received a downstream message")
	}
	go func() {
		_, err := client.Receive()
		read <- err
	}()
	_ = (<-accepted).Close()
	select {
	case err := <-read:
		if err == nil {
			t.Fatal("expected a receive error after the peer closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("QUIC receive stuck after the peer closed")
	}
}
