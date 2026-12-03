package cloudhub

import (
	"crypto/x509"
	"time"

	corev1 "k8s.io/api/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/viaduct/pkg/conn"
)

// certificateAccess gates the private-key stream independently of legacy
// CloudHub admission. The edge client certificates authenticate membership in
// the CA's trust domain; their generic subject does not authenticate node_id
// or project_id. The named Ready Edge Node check is additional authorization,
// not a substitute for certificate verification.
func certificateAccess(lister corev1listers.NodeLister, synced func() bool, caDER []byte, state conn.ConnectionState, nodeID string) func() session.CertificateAccessStatus {
	if nodeID == "" || len(state.PeerCertificates) == 0 || state.PeerCertificates[0] == nil {
		return nil
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil
	}
	roots, intermediates := x509.NewCertPool(), x509.NewCertPool()
	roots.AddCert(ca)
	for _, cert := range state.PeerCertificates[1:] {
		if cert != nil {
			intermediates.AddCert(cert)
		}
	}
	leaf := state.PeerCertificates[0]
	chains, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	if err != nil {
		return nil
	}
	// Record the longest verified chain validity, then avoid any crypto work
	// when checking eligibility for every outgoing certificate.
	var expires time.Time
	for _, chain := range chains {
		until := leaf.NotAfter
		for _, cert := range chain {
			if cert.NotAfter.Before(until) {
				until = cert.NotAfter
			}
		}
		if expires.Before(until) {
			expires = until
		}
	}
	return func() session.CertificateAccessStatus {
		if !time.Now().Before(expires) {
			return session.CertificateExpired
		}
		if !synced() {
			return session.CertificateNodeIneligible
		}
		node, err := lister.Get(nodeID)
		if err != nil || node.DeletionTimestamp != nil {
			return session.CertificateNodeIneligible
		}
		if _, edge := node.Labels[constants.EdgeNodeLabel]; !edge {
			return session.CertificateNodeIneligible
		}
		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				return session.CertificateNodeReady
			}
		}
		return session.CertificateNodeNotReady
	}
}
