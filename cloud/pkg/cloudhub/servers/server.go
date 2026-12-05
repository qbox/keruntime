package servers

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"

	certutil "k8s.io/client-go/util/cert"
	"k8s.io/klog/v2"

	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/handler"
	"github.com/kubeedge/viaduct/pkg/api"
	"github.com/kubeedge/viaduct/pkg/server"
)

// StartCloudHub starts the cloud hub service
func StartCloudHub(messageHandler handler.Handler) {
	// start websocket server
	if hubconfig.Config.WebSocket.Enable {
		go startWebsocketServer(messageHandler)
	}
	// start quic server
	if hubconfig.Config.Quic.Enable {
		go startQuicServer(messageHandler)
	}
}

func createTLSConfig(ca, cert, key []byte, requestClientCert bool) tls.Config {
	// init certificate
	pool := x509.NewCertPool()
	ok := pool.AppendCertsFromPEM(pem.EncodeToMemory(&pem.Block{Type: certutil.CertificateBlockType, Bytes: ca}))
	if !ok {
		panic(fmt.Errorf("fail to load ca content"))
	}

	certificate, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: certutil.CertificateBlockType, Bytes: cert}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
	if err != nil {
		panic(err)
	}
	clientAuth := tls.NoClientCert
	if requestClientCert {
		// Keep legacy admission working. CloudHub verifies the presented
		// client certificate before enabling the private-key stream.
		clientAuth = tls.RequestClientCert
	}
	return tls.Config{
		ClientCAs:    pool,
		ClientAuth:   clientAuth,
		Certificates: []tls.Certificate{certificate},
		MinVersion:   tls.VersionTLS12,
		// has to match cipher used by NewPrivateKey method, currently is ECDSA
		CipherSuites: []uint16{
			tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
			tls.TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256,
		},
	}
}

// NewWebSocketTLSConfig uses the same client-certificate policy for every
// CloudHub WebSocket listener. The HTTP server still admits legacy peers.
func NewWebSocketTLSConfig(config hubconfig.Configure) *tls.Config {
	tlsConfig := createTLSConfig(config.Ca, config.Cert, config.Key, config.DomainCertificateSyncNamespace != "")
	return &tlsConfig
}

func startWebsocketServer(messageHandler handler.Handler) {
	svc := server.Server{
		Type:       api.ProtocolTypeWS,
		TLSConfig:  NewWebSocketTLSConfig(hubconfig.Config),
		AutoRoute:  true,
		ConnNotify: messageHandler.HandleConnection,
		Addr:       fmt.Sprintf("%s:%d", hubconfig.Config.WebSocket.Address, hubconfig.Config.WebSocket.Port),
		ExOpts:     api.WSServerOption{Path: "/"},
	}
	klog.Infof("Starting cloudhub %s server", api.ProtocolTypeWS)
	klog.Exit(svc.ListenAndServeTLS("", ""))
}

func startQuicServer(messageHandler handler.Handler) {
	// The bundled gQUIC transport does not present client certificates to
	// CloudHub. The managed certificate stream is WebSocket-only.
	tlsConfig := createTLSConfig(hubconfig.Config.Ca, hubconfig.Config.Cert, hubconfig.Config.Key, false)
	svc := server.Server{
		Type:       api.ProtocolTypeQuic,
		TLSConfig:  &tlsConfig,
		AutoRoute:  true,
		ConnNotify: messageHandler.HandleConnection,
		Addr:       fmt.Sprintf("%s:%d", hubconfig.Config.Quic.Address, hubconfig.Config.Quic.Port),
		ExOpts:     api.QuicServerOption{MaxIncomingStreams: int(hubconfig.Config.Quic.MaxIncomingStreams)},
	}

	klog.Infof("Starting cloudhub %s server", api.ProtocolTypeQuic)
	klog.Exit(svc.ListenAndServeTLS("", ""))
}
