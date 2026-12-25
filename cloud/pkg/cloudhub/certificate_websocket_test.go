package cloudhub

import (
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	model "github.com/kubeedge/beehive/pkg/core/model"
	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/dispatcher"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/handler"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/servers"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/kubeedge/cloud/pkg/sessionmanager"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/cloudcore/v1alpha1"
	syncfake "github.com/kubeedge/kubeedge/pkg/client/clientset/versioned/fake"
	"github.com/kubeedge/viaduct/pkg/api"
	"github.com/kubeedge/viaduct/pkg/conn"
	"github.com/kubeedge/viaduct/pkg/lane"
	"github.com/kubeedge/viaduct/pkg/mux"
	"github.com/kubeedge/viaduct/pkg/server"
)

// This uses a real TLS listener, Viaduct transport, CloudHub handler and ACK
// dispatcher. Only the Kubernetes API and the receiving edge store are faked.
func TestCertificateDeliveryOverMutualTLSWebSocket(t *testing.T) {
	const nodeName, sourceNamespace, secretName = "edge", "tls-sources", "domain-cert"
	issue := newTestCertificateIssuer(t)
	ca, caKey := issue(&x509.Certificate{BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	serverCert, serverKey := issue(&x509.Certificate{
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, ca, caKey)
	clientCert, clientKey := issue(&x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, ca, caKey)
	otherCert, otherKey := issue(&x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, ca, caKey)
	digest := sha256.Sum256(clientCert.RawSubjectPublicKeyInfo)
	pins := []string{hex.EncodeToString(digest[:])}
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}

	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{constants.EdgeNodeLabel: ""}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: sourceNamespace, Name: secretName, UID: "source-uid", ResourceVersion: "1",
			Labels: map[string]string{constants.ConfigType: constants.Native, constants.AppName: "app", constants.Domain: "old.example", constants.NodeName: nodeName},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{corev1.TLSCertKey: []byte("test-certificate"), corev1.TLSPrivateKeyKey: []byte("test-private-key")},
	}

	kube := fake.NewSimpleClientset(node, secret)
	factory := informers.NewSharedInformerFactory(kube, 0)
	nodes, secrets := factory.Core().V1().Nodes(), factory.Core().V1().Secrets()
	nodesSynced := nodes.Informer().HasSynced
	catalog := certsync.New("tls-catalog", kube, secrets, certsync.WithSourceNamespaces([]string{sourceNamespace}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		catalog.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	factory.Start(ctx.Done())
	waitForRevision := func(after uint64) {
		t.Helper()
		if err := wait.PollImmediate(10*time.Millisecond, 10*time.Second, func() (bool, error) {
			plan := catalog.Snapshot()
			return nodesSynced() && plan != nil && plan.Revision() > after, nil
		}); err != nil {
			t.Fatal("certificate plan did not refresh")
		}
	}
	waitForRevision(0)
	latest := secret.DeepCopy()
	latest.Labels[constants.Domain] = "current.example"
	latest.ResourceVersion = "2"
	before := catalog.Snapshot().Revision()
	if _, err := kube.CoreV1().Secrets(sourceNamespace).Update(ctx, latest, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitForRevision(before)

	// Viaduct registers the WebSocket handler in the HTTP default mux and
	// CloudHub registers message routing in the Viaduct default mux.
	oldHTTP, oldMessages := http.DefaultServeMux, mux.MuxDefault
	http.DefaultServeMux, mux.MuxDefault = http.NewServeMux(), mux.NewMessageMux()
	t.Cleanup(func() { http.DefaultServeMux, mux.MuxDefault = oldHTTP, oldMessages })
	config := v1alpha1.NewDefaultCloudCoreConfig()
	config.Modules.CloudHub.DomainCertificateSyncNamespace = "tls-catalog"
	syncClient := syncfake.NewSimpleClientset()
	manager := sessionmanager.NewSessionManager(config.Modules)
	messages := dispatcher.NewMessageDispatcher(manager, nil, nil, syncClient, "")
	h := handler.NewMessageHandler(60, manager, syncClient, messages, catalog, nil, nil, nil,
		func(state conn.ConnectionState, id string) session.CertificateAccess {
			return certificateAccess(nodes.Lister(), nodesSynced, ca.Raw, state, id, pins)
		}, nil, nil, nil)
	ws := server.NewWSServer(server.Options{AutoRoute: true, ConnNotify: h.HandleConnection}, api.WSServerOption{Path: "/"})
	listener := httptest.NewUnstartedServer(ws)
	tlsConfig := hubconfig.Configure{CloudHub: *config.Modules.CloudHub, Ca: ca.Raw, Cert: serverCert.Raw, Key: serverKeyDER}
	listener.TLS = servers.NewWebSocketTLSConfig(tlsConfig)
	listener.StartTLS()
	t.Cleanup(listener.Close)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	dial := func(cert *x509.Certificate, key *ecdsa.PrivateKey) *websocket.Conn {
		t.Helper()
		dialer := websocket.Dialer{
			HandshakeTimeout: 5 * time.Second,
			TLSClientConfig: &tls.Config{
				RootCAs:      roots,
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Raw}, PrivateKey: key}},
			},
		}
		headers := http.Header{}
		headers.Set("ConnectionUse", string(api.UseTypeMessage))
		headers.Set("node_id", nodeName)
		peer, _, err := dialer.Dial("wss"+strings.TrimPrefix(listener.URL, "https")+"/", headers)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = peer.Close() })
		return peer
	}
	unpinned := dial(otherCert, otherKey)
	_ = unpinned.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := unpinned.ReadMessage(); err == nil {
		t.Fatal("connection with a mismatched key received a message for the pinned node")
	} else if err, ok := err.(net.Error); ok && err.Timeout() {
		t.Fatal("connection with a mismatched key was not closed")
	}

	peer := dial(clientCert, clientKey)
	edge := lane.NewLane(api.ProtocolTypeWS, peer)
	readAndAck := func(op, domain string, typed bool) {
		t.Helper()
		if err := edge.SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
			t.Fatal(err)
		}
		var msg model.Message
		if err := edge.ReadMessage(&msg); err != nil {
			t.Fatalf("read %s for %s: %v", op, domain, err)
		}
		resource := sourceNamespace + "/secret/" + secretName + "/app/" + domain
		if msg.GetOperation() != op || msg.GetResource() != resource {
			t.Fatalf("got %s %s, want %s %s", msg.GetOperation(), msg.GetResource(), op, resource)
		}
		body, err := msg.GetContentData()
		if err != nil {
			t.Fatal(err)
		}
		// This is the decoder used by MetaServer's SQLite imitator.
		_, _, err = unstructured.UnstructuredJSONScheme.Decode(body, nil, new(unstructured.Unstructured))
		if (typed && err != nil) || (!typed && !runtime.IsMissingKind(err)) {
			t.Fatalf("unexpected meta_v2 classification of %s for %s: %v", op, domain, err)
		}
		var wire corev1.Secret
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatal(err)
		}
		if op == model.UpdateOperation {
			if string(wire.Data[corev1.TLSPrivateKeyKey]) != "test-private-key" || msg.GetResourceVersion() != latest.ResourceVersion {
				t.Fatal("managed update did not carry the current certificate data")
			}
		} else if len(wire.Data) != 0 {
			t.Fatal("certificate tombstone carried key material")
		}
		if err := edge.WriteMessage(msg.NewRespByMessage(&msg, "OK")); err != nil {
			t.Fatal(err)
		}
	}
	readAndAck(model.DeleteOperation, "old.example", false)
	readAndAck(model.UpdateOperation, "current.example", true)

	if err := kube.CoreV1().Secrets(sourceNamespace).Delete(ctx, secretName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	readAndAck(model.DeleteOperation, "current.example", true)
	readAndAck(model.DeleteOperation, "old.example", true)
	_ = peer.Close()
	if err := wait.PollImmediate(10*time.Millisecond, 5*time.Second, func() (bool, error) {
		_, ok := manager.GetSession(nodeName)
		return !ok, nil
	}); err != nil {
		t.Fatal("WebSocket read failure did not clean up the session")
	}
	if len(syncClient.Actions()) != 0 {
		t.Fatal("the managed certificate path wrote an ObjectSync")
	}
}
