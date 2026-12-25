# Recovering missing Pod deliveries in CloudCore

These settings are opt-in. They use the existing EdgeCore Pod update and
query response protocol. Test them in a separate CloudCore canary before
changing a serving group. No EdgeCore configuration change is required.

## Configuration

Merge the following fields into the existing configuration. Keep the
current workload and journal namespaces. The values here are examples.

```yaml
modules:
  cloudHub:
    objectSyncOnDemand: true
    objectSyncNamespace: default
    additionalObjectSyncNamespaces: ["e2e-probe"]
    legacyBroadcastCertificateJournalNamespace: miku-legacy-cert-journal
    pendingPodReplayNodeSelector: "ops.example.com/pending-canary=true"
    legacyBroadcastCertificateMessagesPerSecond: 20
    prioritizeRootCAQueryReplies: true
```

* `additionalObjectSyncNamespaces` is optional. List only the extra
  workload namespaces whose Pods should be delivered to the edge. Secrets
  and ConfigMaps in these namespaces require a reference by an active Pod
  assigned to the receiving node. Adding a namespace does not extend the
  Pending, readiness or termination replay scopes, root CA query priority,
  or certificate broadcast scope. Keep system and journal namespaces out
  of this list.
* `pendingPodReplayNodeSelector` limits Pending repair to matching, Ready
  edge Nodes with a locally owned session. An empty selector disables it.
  EdgeController must be enabled. The existing readiness and termination
  replay policies are independent.
* `legacyBroadcastCertificateMessagesPerSecond` caps the transmission rate
  of journaled certificate inserts and updates **per session**, including
  retries. It requires the legacy broadcast certificate journal. A positive
  rate enables an independent ACK worker on WebSocket sessions. QUIC
  sessions apply the same cap on the serial ACK path because writes on
  different streams can arrive out of order. On QUIC, certificate delivery
  can still delay workloads. Zero disables pacing on both transports.
  Existing scope, journal admission and revocation checks still apply.
  A smaller rate extends the time required for a complete first certificate
  sync. At 20/s, allow at least 50 seconds for 1,007 entries,
  plus ACK time, retries and journal preparation.
* `prioritizeRootCAQueryReplies` lets WebSocket sessions send successful
  `kube-root-ca.crt` queries in the primary namespace through the non-ACK
  response queue. Each reply keeps its parent ID. A queued update or retry
  for the same UID carries the latest version already sent on this session
  if its own version is older. The reliable operation still requires an ACK.
  QUIC sessions keep the serial delivery path. The default is false.

The last two options apply to sessions on the configured CloudCore, even
when a Node is outside the Pending selector. Use a separate instance for
a limited rollout. To revert the delivery optimizations, remove the three
replay, pacing and query priority fields, then restart only the canary
through the normal deployment process. Keep on-demand delivery and the
existing journal settings unchanged. Before removing an extra namespace,
retire its workloads while delivery to that namespace is still enabled and
verify their removal on the edge.

## Behavior and acceptance

After informer sync, CloudCore scans the existing Pod cache every 30 seconds
between passes, admitting up to 10 candidates/s per CloudCore with a burst
of two. A Pod must be at least two minutes old, bound, Pending, within
scope and have no start time or container status. Explicit scheduling
failure and terminating Pods are excluded. Pending due to image pulls,
init containers or volume mounts with reported status needs separate
diagnosis.

The normal ordered sender checks the on-demand checkpoint and rechecks the
API Pod and session before delivery. A missing or zero checkpoint can be
repaired. A confirmed version, newer queued update, deletion, changed
identity, or API error blocks replay. The ACK is recorded through the
existing bounded checkpoint writer. Scan cadence is not a recovery SLA.

Monitor `KeRuntime_CloudHub_objectsync_delivery_events_total` by
`result`, especially `pending_pod_candidate`, `pending_pod_confirmed`,
`pending_pod_lookup_failed`, `pending_pod_prepare_failed`,
`pending_pod_replay_ack`, `pending_pod_replay_ack_timeout`,
`root_ca_query_reply` and `legacy_broadcast_ack_timeout`. A successful
wire ACK alone does not prove Pod readiness. Check the same Pod UID,
container restart count, projected volume, application health, certificate
convergence and real media playback before admitting traffic.
