package cloudhub

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"time"

	corev1 "k8s.io/api/core/v1"
	corev1listers "k8s.io/client-go/listers/core/v1"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	"github.com/kubeedge/viaduct/pkg/conn"
)

// certificateAccess verifies trust-domain membership, and proves node identity
// only when the verified TLS leaf's public key is pinned by a CloudCore operator.
// CSR-controlled CN/SAN fields and the node_id header are not identity proofs.
func certificateAccess(lister corev1listers.NodeLister, synced func() bool, caDER []byte, state conn.ConnectionState, nodeID string, pins []string) session.CertificateAccess {
	denied := session.CertificateAccess{RejectConnection: len(pins) != 0}
	if nodeID == "" || len(state.PeerCertificates) == 0 || state.PeerCertificates[0] == nil {
		return denied
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		return denied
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
		return denied
	}
	var bound bool
	if len(pins) != 0 {
		digest := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
		fingerprint := hex.EncodeToString(digest[:])
		for _, pin := range pins {
			if pin == fingerprint {
				bound = true
				break
			}
		}
		if !bound {
			return denied
		}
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
	check := func() session.CertificateAccessStatus {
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
	return session.CertificateAccess{Check: check, NodeBound: bound}
}
