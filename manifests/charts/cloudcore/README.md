# CloudCore Application

Visit https://github.com/kubeedge/kubeedge for more information.

## Install examples

```
helm upgrade --install cloudcore ./cloudcore --namespace kubeedge --create-namespace -f ./cloudcore/values.yaml --set cloudCore.modules.cloudHub.advertiseAddress[0]=192.168.88.6
```

> Note that the parameter `cloudCore.modules.cloudHub.advertiseAddress` is indispensable to start the KubeEdge cloudcore component on the cloud side.

> Add `--dry-run` if only for testing purposes.

## Custom Values

### cloudcore

- `cloudCore.modules.cloudHub.advertiseAddress`, defines the unmissable public IPs which can be accessed by edge nodes.
- `cloudCore.modules.cloudHub.dnsNames`, defines the domain names which can be accessed by edge nodes.
- `cloudCore.hostNetWork`, default `true`, which shares the host network, used for setting the forward iptables rules on the host.
- `cloudCore.image.repository`, default `kubeedge`, defines the image repo.
- `cloudCore.image.tag`, default `v1.12.0`, defines the image tag.
- `cloudCore.image.pullPolicy`, default `IfNotPresent`, defines the policies to pull images.
- `cloudCore.image.pullSecrets`, defines the secrets to pull images.
- `cloudCore.labels`, defines the labels.
- `cloudCore.annotations`, defines the annotations.
- `cloudCore.affinity`, `cloudCore.nodeSelector`, `cloudCore.tolerations`, defines the node scheduling policies.
- `cloudCore.resources`, defines the resources limits and requests.
- `cloudCore.modules.cloudHub.nodeLimit`, defines the edge nodes limits.
- `cloudCore.modules.cloudHub.objectSyncNamespace`, optionally restrict the legacy ObjectSync informer to one workload namespace. Requires DynamicController disabled and does not enable on-demand mode. The experimental canary requires [dedicated CloudCore YAML](../../../docs/proposals/cloudcore-domain-certificate-sync.md#experimental-on-demand-checkpoint-canary). The chart rejects `objectSyncOnDemand: true`.
- `cloudCore.modules.cloudHub.stateNamespace`, the dedicated CloudHub state namespace (default `kubeedge`). Keep it separate from the certificate catalog and sources. For a custom namespace, use `keadm gettoken --namespace`.
- `cloudCore.modules.cloudHub.domainCertificateSyncNamespace`, an existing catalog namespace. Leave empty (default) to disable native domain certificate sync.
- `cloudCore.modules.cloudHub.domainCertificateSyncSourceNamespaces`, explicit allowlist of source Secret namespaces, required when enabled.
- `cloudCore.modules.cloudHub.domainCertificateSyncNodeKeyPins`, a map from node names to lists of lowercase SHA-256 DER SPKI fingerprints. Required for each node receiving directed updates.
- `cloudCore.modules.cloudHub.domainCertificateSyncMaxRoutes`, admission quota for new routes, split among 32 hash buckets. Existing history is not deleted and may already exceed the quota. Use at least 32, or 0 for the default of 10000.
- `cloudCore.modules.cloudHub.domainCertificateSyncMessagesPerSecond`, per-replica send rate. Default 1000.
- `cloudCore.modules.cloudHub.domainCertificateSyncBurst`, per-replica send burst. Default 100.
- `cloudCore.modules.cloudHub.websocket.enable`, default `true`.
- `cloudCore.modules.cloudHub.quic.enable`, default `false`.
- `cloudCore.modules.cloudHub.https.enable`, default `true`.
- `cloudCore.modules.cloudStream.enable`, default `true`.
- `cloudCore.modules.dynamicController.enable`,  default `false`.
- `cloudCore.modules.router.enable`,  default `false`.
- `cloudCore.service.type`,  default `NodePort`.
- `cloudCore.service.cloudhubNodePort`,  default `30000`, which defines the exposed node port for cloudhub service.
- `cloudCore.service.cloudhubQuicNodePort`,  default `30001`, which defines the exposed node port for cloudhub quic protocol.
- `cloudCore.service.cloudhubHttpsNodePort`,  default `30002`, which defines the exposed node port for cloudhub https protocol.
- `cloudCore.service.cloudstreamNodePort`,  default `30003`, which defines the exposed node port for cloud stream service.
- `cloudCore.service.tunnelNodePort`,  default `30004`, which defines the exposed node port for cloud tunnel service.
- `cloudCore.service.annotations`, defines the annotations for service.

Domain certificate sync requires WebSocket and disables coexistence with QUIC
and DynamicController. EdgeCore must present a CloudCore CA client-auth certificate
directly to CloudHub. Use TLS passthrough for a proxy or load balancer. See the [domain certificate sync proposal](../../../docs/proposals/cloudcore-domain-certificate-sync.md) for permissions, node pinning, and rollout.

### iptables-manager
- `iptablesManager.enable`,  default `true`
- `iptablesManager.mode`,  default `internal`, can be modified to `external`, the external mode will set up a iptables manager component which shares the host network. That mode can be enabled on version > v1.8.2. See pr https://github.com/kubeedge/kubeedge/pull/3265.
- `iptablesManager.image.repository`, default `kubeedge`, defines the image repo.
- `iptablesManager.image.tag`, default `v1.12.0`, defines the image tag.
- `iptablesManager.image.pullPolicy`, default `IfNotPresent`, defines the policies to pull images.
- `iptablesManager.image.pullSecrets`, defines the secrets to pull images.
- `iptablesManager.labels`, defines the labels.
- `iptablesManager.annotations`, defines the annotations.
- `iptablesManager.affinity`, `iptablesManager.nodeSelector`, `iptablesManager.tolerations`, defines the node scheduling policies.
- `iptablesManager.resources`, defines the resources limits and requests.

## Uninstall

```
helm uninstall cloudcore -n kubeedge
kubectl delete ns kubeedge
```