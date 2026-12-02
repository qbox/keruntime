# CloudCore native domain certificate sync

Native domain certificates can fan out to every edge node. Tracking each
successful push as an ObjectSync creates one Kubernetes object per node and
certificate. The opt-in certificate stream instead records **one entry per
historical certificate route**, grouped into ConfigMap shards. Active sessions
remember a scan cursor and a bounded retry set, not a per-certificate
checkpoint. Certificate material remains in the original Kubernetes Secret;
the route catalog stores only namespaces, names, app/domain suffixes and target
scopes.

## Enablement and scope

Use a dedicated, existing namespace for the route catalog. All CloudCore
replicas serving the same set of nodes must use the same catalog namespace,
source allowlist and route limit:

```yaml
modules:
  cloudHub:
    domainCertificateSyncNamespace: kubeedge-certsync
    domainCertificateSyncSourceNamespaces: [appsd-certificates]
    domainCertificateSyncMaxRoutes: 10000
    domainCertificateSyncMessagesPerSecond: 1000
    domainCertificateSyncBurst: 100
```

Omit `domainCertificateSyncNamespace` (or set it to an empty string) to keep
legacy sync. Enable CloudHub and WebSocket, and disable QUIC: the bundled
QUIC transport cannot authenticate the client certificate for this stream.
Leave the feature disabled in deployments that still require QUIC. Both the catalog namespace
and source namespaces must be DNS-1123 labels; the source list must be nonempty
and must not contain duplicates. `domainCertificateSyncMaxRoutes` must be `0`
(use the default of 10000) or at least 32. Set the same fields under
`cloudCore.modules.cloudHub` in Helm values. CloudCore needs `get/list/watch` on
the source Secrets, `list/watch` on Nodes, and `list/create/update` on ConfigMaps
in the catalog namespace. The standard CloudCore role already
includes these privileges. Only ConfigMaps with both the reserved
`kubeedge-certsync-routes-` prefix and the `certsync.kubeedge.io/catalog=routes-v1`
label are excluded from legacy watch, replay and query, even after disabling sync.

This mode is for **dedicated AppSD domain certificate Secrets**: `configType` is
`native`, and both `appName` and `domain` are non-empty. `nodeName` absent means
all connected edge nodes; present and non-empty means only that node; present
and empty targets no node. These Secrets are pushed to the existing AppSD cache
and no longer served through the legacy edge Secret query. Audit this label set
inside the allowlisted namespaces before enabling; do not use it for Secrets
that also need to be mounted by Pods or queried through the legacy path. Secrets
outside the allowlist and ordinary Secrets, ConfigMaps and Pods
remain on their legacy paths. Neither EdgeCore nor AppSD needs an upgrade.

The managed stream (updates and tombstones) requires a valid client-auth
certificate from the CloudCore CA and an existing Kubernetes Node with the edge
role label and `Ready=True`. CloudHub requests the existing EdgeCore TLS client
certificate without changing admission for ordinary traffic. It waits for the
Node cache to sync and rechecks membership and readiness before each send. A
node that regains eligibility receives a fresh replay. Verify certificate
issuance, renewal and readiness on canary nodes before rollout.

Existing EdgeCore client certificates establish membership in the CA's trust
domain, but do not cryptographically bind the `node_id` or `project_id` header.
The node lookup is not proof of identity, and this stream does **not** provide
isolation between projects sharing a CA/CloudHub. Only enable it on a trusted
edge network within a single trust domain; keep certificate enrollment and
client credentials protected. Do not enable it for mutually untrusted projects.

## Delivery and recovery

CloudCore persists each route before publishing a delivery plan, then sends
updates and exact-key deletions over the existing edge connection protocol. It
requires ACKs within each source; a missing ACK backs off only that source
and lets other sources proceed. Each connection retains up to 32 active retry
sources. When the set fills or a source exhausts five attempts, CloudCore logs
that background repair was scheduled. New revisions continue to be delivered;
small batched repair scans of current desired state revisit deferred sources.
Repair may resend already-applied operations but does not forget pending
revocations. Operations on the same source remain ordered. On any new connection it replays
current certificates and retired keys for that node; it
does not assume an EdgeCore restart or redeployment cleared SQLite. Retired keys
are retained without a TTL: a removed key might still be present on an edge
that has been offline for an arbitrary duration. A same-key replacement wins
over an older deletion, and changing a route retires the old exact suffix.
This is eventual reconciliation, not a cross-connection write fence. An ACK
confirms edge metadata handling, not application reload. One worker per shard
starts a node's HTTP status reports in lifecycle order within a CloudCore
replica, with a 30-second deadline per request. Full queues still apply
backpressure rather than dropping connect events (which also trigger legacy
snapshots). This does not order legacy snapshot goroutines, remote effects after
a timeout, or reports sent by different CloudCore replicas. A reconnect that
replaces a session does not consume a second node slot in either sync mode.

The catalog scales with active and historical **distinct routes**, and is shared
across CloudCore replicas. Full replay still sends one message per applicable
certificate or retired key to each reconnecting node. The stream rate-limits
writes per CloudCore; stage large reconnect batches. The route limit is divided
across 32 hash buckets, so a bucket can fill before reaching the total. When a
bucket is full, new routes in that bucket are withheld. If the configured limit
is lowered so that any bucket's existing history exceeds its new share,
**all** new routes are withheld until the limit is raised above the existing
usage in each bucket. In both cases, already registered routes can still rotate
or be revoked. Keep writes to allowlisted source namespaces and the catalog
restricted to trusted producers. Do not change the quota or allowlist
independently on different replicas.

CloudHub admits connections while the certificate catalog initializes or is
unhealthy. Existing non-certificate traffic still follows its normal path; new
managed certificate routes are withheld until a valid plan is published. Watch
`KeRuntime_CloudHub_domain_certificate_catalog_healthy` (`-1` disabled, `0`
initializing/degraded, `1` healthy) and the catalog error logs. After startup a
failed refresh retains the last valid plan. Initial and large reconciliations
request complete Secret objects only for `configType=native`; unmatched
known names are confirmed via targeted GETs or a paged metadata-only LIST, so
unrelated Secret `.data` fields are not returned as part of the bulk scan.
Check the namespace, access, quota and shard integrity before restarting
affected CloudCore replicas.

Treat catalog ConfigMaps as persistent control-plane data. Back them up and
restore missing/corrupted shards from a trusted backup; never recreate them as
empty to clear the alarm. A running replica rejects loss of routes seen in its
previous snapshot. After restart it can validate shard format and continuity,
but cannot detect every missing shard (e.g. loss of an entire bucket or its
last page); compare the catalog against backup if loss is suspected. Removing a
namespace from the allowlist does not erase its history; it returns that
namespace to the legacy path. Do not prune historical routes without proof that
no edge cache can still hold the old keys, even if a Node object was removed.

## Rollout and legacy ObjectSync cleanup

1. Audit certificate labels, dedicated usage, namespace/RBAC and existing
   reconciliation health. Existing ObjectSync caches still need to list the
   old objects at CloudCore startup; this feature does not solve that startup
   bottleneck. Validate the chosen build and available API capacity first.
2. Roll the binary with the feature disabled, then validate the enabled path
   with isolated test nodes or a controlled canary. Keep production nodes from
   moving between enabled and legacy replicas during the cutover: a legacy
   replica can resend out-of-scope Secrets and recreate ObjectSync records.
   Do not disable the feature while continuing managed route changes unless
   the legacy behavior is acceptable. Keep the catalog when rolling back.
3. Test with an existing EdgeCore database: disconnect a node, rotate and
   delete a certificate, and reconnect it to a different CloudCore. Verify
   lookup via AppSD, reassignment, and same-name replacement. Also verify that
   ordinary Secret delivery still works and managed pushes create no new
   ObjectSyncs.
4. This feature deliberately does **not** bulk-delete legacy ObjectSyncs.
   After the cutover, inventory them with pagination and clean up only
   positively identified records, with a dry run, throttling and UID/resource
   version preconditions. A live Secret must match namespace, name and UID
   for automated attribution. An orphan ObjectSync does not record the
   app/domain suffix: if a certificate was deleted or relabeled before
   registration, recover its old route from trusted inventory or verify the
   affected edge caches before retiring the legacy record. Never delete all
   Secret ObjectSyncs by resource kind alone.
