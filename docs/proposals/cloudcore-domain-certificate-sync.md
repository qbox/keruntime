# CloudCore native domain certificate sync

Native domain certificates can fan out to every edge node. Tracking each
successful push as an ObjectSync creates one Kubernetes object per node and
certificate. The opt-in certificate stream instead records **one entry per
historical certificate route**, grouped into ConfigMap shards. Active sessions
remember one in-memory revision, not a per-certificate checkpoint. Certificate
material remains in the original Kubernetes Secret; the route catalog stores
only namespaces, names, app/domain suffixes and target scopes.

## Enablement and scope

Use a dedicated, existing namespace for the route catalog. All CloudCore
replicas serving the same set of nodes must use the same namespace:

```yaml
modules:
  cloudHub:
    domainCertificateSyncNamespace: kubeedge-certsync
```

Omit the field (or set it to an empty string) to keep the legacy sync mode.
CloudCore needs `get/list/watch` on the source Secrets and `list/create/update`
on ConfigMaps in the catalog namespace. The standard CloudCore role already
includes these privileges. Reserve ConfigMap names beginning with
`kubeedge-certsync-routes-` for the catalog.

This mode is for **dedicated AppSD domain certificate Secrets**: `configType` is
`native`, and both `appName` and `domain` are non-empty. `nodeName` absent means
all connected edge nodes; present and non-empty means only that node; present
and empty targets no node. These Secrets are pushed to the existing AppSD cache
and no longer served through the legacy edge Secret query. Audit this label set
before enabling; do not use it for Secrets that also need to be mounted by Pods
or fetched through the legacy query. Ordinary Secrets, ConfigMaps and Pods
remain on their legacy paths. Neither EdgeCore nor AppSD needs an upgrade.

## Delivery and recovery

CloudCore persists each route before publishing a delivery plan, then sends
updates and exact-key deletions over the existing edge connection protocol. It
advances a session's revision only after ACKs for the entire plan. On any new
connection it replays current certificates and retired keys for that node; it
does not assume an EdgeCore restart or redeployment cleared SQLite. Retired keys
are retained without a TTL: a removed key might still be present on an edge
that has been offline for an arbitrary duration. A same-key replacement wins
over an older deletion, and changing a route retires the old exact suffix.
This is eventual reconciliation, not a cross-connection write fence; an ACK
confirms edge metadata handling, not that an application has reloaded the
certificate.

The catalog scales with active and historical **distinct routes**, and is shared
across CloudCore replicas. Full replay still sends one message per applicable
certificate or retired key to each reconnecting node. The stream rate-limits
writes per CloudCore; stage large reconnect batches. Treat the catalog as
persistent control-plane data: back it up, restrict writes, and do not delete or
expire keys merely because a node has been offline for a long time.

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
