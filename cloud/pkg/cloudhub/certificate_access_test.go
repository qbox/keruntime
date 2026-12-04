package cloudhub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/viaduct/pkg/api"
	"github.com/kubeedge/viaduct/pkg/conn"
	"github.com/kubeedge/viaduct/pkg/server"
)

func newTestCertificateIssuer(t *testing.T) func(*x509.Certificate, *x509.Certificate, *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	now := time.Now()
	serial := int64(0)
	return func(template, parent *x509.Certificate, signer *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
		t.Helper()
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		serial++
		template.SerialNumber = big.NewInt(serial)
		template.NotBefore = now.Add(-time.Hour)
		if template.NotAfter.IsZero() {
			template.NotAfter = now.Add(time.Hour)
		}
		if parent == nil {
			parent, signer = template, key
		}
		der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return cert, key
	}
}

func TestCertificateAccessRequiresTrustedClientAndReadyEdgeNode(t *testing.T) {
	now := time.Now()
	issue := newTestCertificateIssuer(t)
	ca, key := issue(&x509.Certificate{BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	client, clientKey := issue(&x509.Certificate{
		Subject: pkix.Name{CommonName: "edge"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca, key)
	otherClient, otherClientKey := issue(&x509.Certificate{
		Subject: pkix.Name{CommonName: "edge"}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}, ca, key)
	digest := sha256.Sum256(client.RawSubjectPublicKeyInfo)
	pins := []string{hex.EncodeToString(digest[:])}
	serverOnly, _ := issue(&x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}, ca, key)
	expired, _ := issue(&x509.Certificate{NotAfter: now.Add(-time.Minute), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, ca, key)
	untrusted, _ := issue(&x509.Certificate{ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}, nil, nil)

	store := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	lister := corev1listers.NewNodeLister(store)
	synced := false
	access := func(node string, cert *x509.Certificate, nodePins ...string) session.CertificateAccess {
		state := conn.ConnectionState{}
		if cert != nil {
			state.PeerCertificates = []*x509.Certificate{cert}
		}
		return certificateAccess(lister, func() bool { return synced }, ca.Raw, state, node, nodePins)
	}
	for name, rejected := range map[string]*x509.Certificate{"missing": nil, "wrong CA": untrusted, "server-only": serverOnly, "expired": expired} {
		if a := access("edge", rejected); a.Check != nil || a.RejectConnection || a.NodeBound {
			t.Fatalf("accepted %s client certificate", name)
		}
	}
	eligible := access("edge", client).Check
	if eligible == nil || eligible() != session.CertificateNodeIneligible {
		t.Fatal("trusted certificate must obtain a predicate; unsynced cache must deny")
	}
	synced = true
	if eligible() != session.CertificateNodeIneligible {
		t.Fatal("authorized unknown node")
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge"}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue}, {Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
	}}}
	if err := store.Add(node); err != nil {
		t.Fatal(err)
	}
	if eligible() != session.CertificateNodeIneligible {
		t.Fatal("authorized node without the edge role")
	}
	edge := node.DeepCopy()
	edge.Labels = map[string]string{constants.EdgeNodeLabel: ""}
	if err := store.Update(edge); err != nil {
		t.Fatal(err)
	}
	if eligible() != session.CertificateNodeReady || access("other", client).Check() != session.CertificateNodeIneligible {
		t.Fatal("did not distinguish a Ready edge node from an unknown name")
	}
	for name, rejected := range map[string]*x509.Certificate{"missing": nil, "wrong CA": untrusted, "same subject with another key": otherClient} {
		if a := access("edge", rejected, pins...); !a.RejectConnection || a.Check != nil || a.NodeBound {
			t.Fatalf("pinned node accepted %s", name)
		}
	}
	if a := access("edge", client, pins...); a.RejectConnection || !a.NodeBound || a.Check() != session.CertificateNodeReady {
		t.Fatal("did not establish node identity for the pinned key")
	}
	if a := access("edge", client); a.RejectConnection || a.NodeBound || a.Check() != session.CertificateNodeReady {
		t.Fatal("unconfigured node should be eligible for broadcast but not node-bound")
	}
	// Exercise the actual Viaduct WebSocket handshake: PeerCertificates must
	// come from TLS, not from a field supplied in the upgrade headers.
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	states := make(chan conn.ConnectionState, 2)
	mux := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	t.Cleanup(func() { http.DefaultServeMux = mux })
	ws := server.NewWSServer(server.Options{ConnNotify: func(c conn.Connection) { states <- c.ConnectionState() }}, api.WSServerOption{Path: "/test-cert-stream"})
	listener := httptest.NewUnstartedServer(http.HandlerFunc(ws.ServeHTTP))
	listener.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, ClientCAs: roots}
	listener.StartTLS()
	defer listener.Close()
	url := "wss" + strings.TrimPrefix(listener.URL, "https") + "/test-cert-stream"
	for _, tc := range []struct {
		cert  *x509.Certificate
		key   *ecdsa.PrivateKey
		bound bool
	}{
		{},
		{otherClient, otherClientKey, false},
		{client, clientKey, true},
	} {
		dialer := websocket.Dialer{TLSClientConfig: listener.Client().Transport.(*http.Transport).TLSClientConfig.Clone()}
		if tc.cert != nil {
			dialer.TLSClientConfig.Certificates = []tls.Certificate{{Certificate: [][]byte{tc.cert.Raw}, PrivateKey: tc.key}}
		}
		headers := http.Header{}
		headers.Set("node_id", "edge")
		peer, _, err := dialer.Dial(url, headers)
		if err != nil {
			t.Fatal(err)
		}
		_ = peer.Close()
		select {
		case state := <-states:
			a := certificateAccess(lister, func() bool { return synced }, ca.Raw, state, state.Headers.Get("node_id"), pins)
			if a.NodeBound != tc.bound || a.RejectConnection == tc.bound || (a.Check != nil && a.Check() == session.CertificateNodeReady) != tc.bound {
				t.Fatalf("unexpected node binding after handshake: bound=%t rejected=%t", a.NodeBound, a.RejectConnection)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing WebSocket connection notification")
		}
	}
	notReady := edge.DeepCopy()
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	if err := store.Update(notReady); err != nil {
		t.Fatal(err)
	}
	if eligible() != session.CertificateNodeNotReady {
		t.Fatal("NotReady edge should be allowed revocation only")
	}
	if err := store.Delete(notReady); err != nil {
		t.Fatal(err)
	}
	if eligible() != session.CertificateNodeIneligible {
		t.Fatal("authorized node after deletion")
	}
}
