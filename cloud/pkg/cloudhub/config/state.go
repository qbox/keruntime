package config

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/kubeedge/kubeedge/common/constants"
)

// These Secrets belong to the cloud control plane, not to edge workloads.
const (
	TokenSecretName      = "tokensecret"
	CaSecretName         = "casecret"
	CloudCoreSecretName  = "cloudcoresecret"
	TokenDataName        = "tokendata"
	CaKeyDataName        = "cakeydata"
	CloudCoreKeyDataName = "cloudcorekeydata"
)

// IsStateCredential protects the configured and original state namespaces.
// Match the credential data key elsewhere too, to protect another CloudCore
// group using a different state namespace on the same API server.
func (c Configure) IsStateCredential(namespace, name string, hasData func(string) bool) bool {
	var key string
	switch name {
	case TokenSecretName:
		key = TokenDataName
	case CaSecretName:
		key = CaKeyDataName
	case CloudCoreSecretName:
		key = CloudCoreKeyDataName
	default:
		return false
	}
	return namespace == constants.SystemNamespace || namespace == c.ResolvedStateNamespace() || (hasData != nil && hasData(key))
}

func (c Configure) IsStateSecret(secret *corev1.Secret) bool {
	return secret != nil && c.IsStateCredential(secret.Namespace, secret.Name, func(key string) bool {
		_, ok := secret.Data[key]
		return ok
	})
}
