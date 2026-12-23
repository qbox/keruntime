---
title: Visit Applications on Edge from Cloud
creation-date: 2026-12-23
status: Implemented
---

# Visit Applications on Edge from Cloud

- [Summary](#summary)
- [Motivation](#motivation)
  - [Goals](#goals)
  - [Non-goals](#non-goals)
- [Architecture and Message Flow](#architecture-and-message-flow)
  - [Downstream Request](#downstream-request)
  - [Upstream Response](#upstream-response)
  - [Message Envelope](#message-envelope)
- [Configuration](#configuration)
  - [Prerequisites: CRDs and RBAC](#prerequisites-crds-and-rbac)
  - [CloudCore Configuration](#cloudcore-configuration)
  - [Exposing the Router HTTP Port](#exposing-the-router-http-port)
  - [EdgeCore Configuration](#edgecore-configuration)
  - [Edge Application Network Requirements](#edge-application-network-requirements)
- [API and Rule Definition](#api-and-rule-definition)
  - [RuleEndpoint and Rule Examples](#ruleendpoint-and-rule-examples)
  - [Calling Convention](#calling-convention)
  - [Response and Error Semantics](#response-and-error-semantics)
- [Visiting Multiple Apps and Multiple Edge Nodes](#visiting-multiple-apps-and-multiple-edge-nodes)
  - [One Rule for Many Nodes](#one-rule-for-many-nodes)
  - [Cloud-Side Fan-Out](#cloud-side-fan-out)
  - [Multiple Apps on the Same Node](#multiple-apps-on-the-same-node)
- [Asynchronous Alternative: REST to EventBus](#asynchronous-alternative-rest-to-eventbus)
- [Operational Constraints and Caveats](#operational-constraints-and-caveats)
- [Verification Procedure](#verification-procedure)
- [Alternatives Considered](#alternatives-considered)
- [References](#references)

## Summary

A standalone service running on the cloud side can visit HTTP APIs exposed by
applications running on edge nodes by using KubeEdge's built-in **Router** module
with a `rest -> servicebus` rule.

The caller sends an HTTP request to a dedicated router HTTP server inside
CloudCore (default port `9443`). CloudCore's router resolves the matching
`Rule` and `RuleEndpoint` objects, encapsulates the HTTP request in a KubeEdge
message, and sends it over the existing CloudHub-to-EdgeHub channel to the edge
node named in the request URL. EdgeCore's **ServiceBus** module then performs a
local HTTP request to `127.0.0.1:<service_port>` on that edge node and returns the
application's HTTP response back through CloudHub to the original caller.

This capability is implemented by the existing KubeEdge Router, CloudHub,
EdgeHub, and ServiceBus components. `EdgeApplication` CRDs and workload placement
controllers are responsible for deploying applications to edge nodes; they do
not provide a task-request delivery API.

## Motivation

Cloud-resident control services, schedulers, and task dispatchers often need to
invoke business APIs on applications running on edge nodes, where network
conditions prevent direct inbound connections from the cloud to edge pods or
hosts.

KubeEdge already maintains outbound edge-to-cloud connections through EdgeHub
and provides cloud-to-edge rule-based routing, but operators and developers need
a single, end-to-end description of how a cloud-side caller uses that path to
reach edge applications and how to configure every hop.

### Goals

- Describe how a standalone cloud-side service invokes HTTP APIs on applications
  running on one or more edge nodes through a CloudCore API endpoint.
- Explain the complete message path across Router, EdgeController, CloudHub,
  EdgeHub, and ServiceBus, including response correlation.
- Specify the exact CloudCore, EdgeCore, `RuleEndpoint`, and `Rule` configuration
  required to enable the chain.
- Document how to address multiple edge nodes and multiple applications, and
  define the behavior and limitations of this mechanism.

### Non-goals

- Replacing Kubernetes workload placement (`Deployment`, `DaemonSet`,
  `EdgeApplication`, etc.) or service discovery (`Service`, EdgeMesh).
- Providing durable task queues, guaranteed delivery, or offline store-and-forward
  for application task messages.
- Providing load balancing across pod replicas on the same edge node.
- Adding TLS termination or user authentication to the Router HTTP listener.

## Architecture and Message Flow

```text
+-----------------------------------+
| Standalone service on cloud side  |
+-------------------|---------------+
                    | HTTP (plain) :9443
                    | POST /<node>/<ns>/<sourcePath>
                    v
+-----------------------------------+
| CloudCore: Router module          |
|  - RestHandler (:9443)            |
|  - rest source provider           |
|  - servicebus target provider     |
+-------------------|---------------+
                    | beehive message (source=router_servicebus, group=user)
                    | resource=node/<node>/<service_port>:<targetPath>[?query]
                    v
+-----------------------------------+
| CloudCore: CloudHub               |
|  - local node session lookup      |
|  - no-ACK queue (group=user)      |
|  - TrimMessage -> <port>:<path>   |
+-------------------|---------------+
                    | existing cloud-edge channel (WebSocket / QUIC, etc.)
                    v
+-----------------------------------+
| EdgeCore: EdgeHub                 |
|  - group=user, source=router_servicebus
|  - routes to ServiceBus module    |
+-------------------|---------------+
                    v
+-----------------------------------+
| EdgeCore: ServiceBus              |
|  - HTTP client ->                 |
|  http(s)://127.0.0.1:<port><path> |
+-------------------|---------------+
                    |
                    v
+-----------------------------------+
| Edge Application HTTP server      |
+-----------------------------------+
```

Rule and `RuleEndpoint` objects are watched by CloudCore's `edgeController` via
Kubernetes informers. `ContextMessageLayer.Send` diverts messages whose resource
type is `rule` or `ruleendpoint` to the local `router` module rather than to
CloudHub. The router module's rule manager builds the source and target provider
instances and registers the REST listener.

The REST listener is started lazily when the first rest-type source is created;
enabling `modules.router.enable: true` alone does not bind port `9443` until at
least one rule with a `rest` source is loaded.

### Downstream Request

1. `RestHandler.httpHandler` accepts requests on `/` and matches the URL path
   against registered rule source patterns. The first URL segment after `/` is
   interpreted as `<node_name>`.
2. The handler reads up to 12 MiB of request body and invokes the matched rule's
   handler with a generated `messageID`, the original `*http.Request`, request
   body, and timeout (`restTimeout`, default 60 seconds).
3. `Rest.Forward` extracts:
   - `nodeName`: segment 1 of `RequestURI` (`/<nodeName>/...`);
   - `method` and `header` from the incoming HTTP request;
   - `data` from the request body;
   - `param` as the portion of the remaining URI after `r.Path` (so a URL query
     string such as `?requestId=1` becomes `?requestId=1`).
4. `servicebus.ServiceBus.GoToTarget` constructs a message with resource
   `node/<nodeName>/<service_port>:<targetPath>` (appending `?<param>` when query
   parameters are present), operation equal to the HTTP method, and body set to
   a JSON-encoded `common/types.HTTPRequest`. Its route is
   `source=router_servicebus`, `group=user`, sent to CloudHub.
5. CloudHub's downstream dispatcher extracts `<nodeName>` from
   `node/<nodeName>/...`, looks up the session **in its own process memory**, and
   enqueues the message. Messages in group `user` bypass ACK-based reliability
   storage. Before transmission, `TrimMessage` removes the leading
   `node/<nodeName>/` prefix, leaving `<service_port>:<targetPath>`.

### Upstream Response

1. On EdgeCore, `EdgeHub` receives messages in group `user`. When
   `source == router_servicebus` (and `ParentID` is empty), it forwards the
   message to the ServiceBus module.
2. ServiceBus splits the resource at `:` into port and path. It unmarshals the
   `HTTPRequest`, defaults protocol to `http` when unset, and executes:
   `http(s)://127.0.0.1:<port><path>` using the forwarded method, headers, and
   body.
3. ServiceBus reads the application response body (up to `maxBodySize`, 5 MB) and
   builds an `HTTPResponse{Header, StatusCode, Body}`. It sends a response message
   with `ParentID` set to the original message ID, operation `upload`, and group
   `user` through the Hub group back to CloudHub.
4. CloudHub's upstream dispatcher routes `upload` messages in group `user` to the
   CloudCore `router` module.
5. The router's `MessageHandler` sees a non-empty `ParentID` and invokes the
   registered callback for that message ID. `Rest.Forward` converts the
   `HTTPResponse` back into an `http.Response`, and `RestHandler` writes its
   status code, headers, and body to the original caller.

### Message Envelope

| Direction | Field | Value |
| --- | --- | --- |
| Cloud to edge | `Source` | `router_servicebus` |
| Cloud to edge | `Group` | `user` |
| Cloud to edge | `Resource` (pre-trim) | `node/<nodeName>/<service_port>:<targetPath>[?query]` |
| Cloud to edge | `Resource` (on wire / edge) | `<service_port>:<targetPath>[?query]` |
| Cloud to edge | `Operation` | Original HTTP method (`POST`, `GET`, etc.) |
| Cloud to edge | `Header.ID` | Router-generated `messageID` |
| Cloud to edge | `Header.ParentID` | `""` |
| Cloud to edge | `Content` | `common/types.HTTPRequest{Method, Header, Body, Protocol}` |
| Edge to cloud | `Group` / `Operation` | `user` / `upload` |
| Edge to cloud | `Header.ParentID` | Request `Header.ID` (used for router callback lookup) |
| Edge to cloud | `Content` | `common/types.HTTPResponse{Header, StatusCode, Body}` |

## Configuration

### Prerequisites: CRDs and RBAC

The cluster must have the router CRDs installed:

```bash
kubectl get crd rules.rules.kubeedge.io ruleendpoints.rules.kubeedge.io
```

If they are absent, apply them from this repository:

```bash
kubectl apply -f build/crds/router/router_v1_rule.yaml
kubectl apply -f build/crds/router/router_v1_ruleEndpoint.yaml
```

`keadm` installs these CRDs, and the CloudCore Helm chart ships them under
`manifests/charts/cloudcore/crds/`. CloudCore's ClusterRole already includes
permissions for `rules.kubeedge.io` resources (`rules`, `ruleendpoints`, and
status subresources).

`edgeController` must remain enabled in CloudCore because it watches the CRDs and
forwards them to the router module.

### CloudCore Configuration

Merge the following into the existing `cloudcore.yaml` (typically
`/etc/kubeedge/config/cloudcore.yaml` on a host deployment, or the `cloudcore`
ConfigMap under `data.cloudcore.yaml` when deployed in Kubernetes). Preserve the
file's existing `apiVersion`:

```yaml
modules:
  edgeController:
    enable: true
  router:
    enable: true
    address: 0.0.0.0
    port: 9443
    restTimeout: 60
```

Defaults from `pkg/apis/componentconfig/cloudcore/v1alpha1/default.go`:

| Setting | Default | Meaning |
| --- | --- | --- |
| `modules.router.enable` | `false` | Enables the router module. |
| `modules.router.address` | `0.0.0.0` | Bind address of the REST listener. |
| `modules.router.port` | `9443` | Bind port of the REST listener. |
| `modules.router.restTimeout` | `60` | Seconds the router waits for an edge response. |

For Helm installations, `cloudCore.modules.router.enable=true` enables the module
in the ConfigMap. The chart's `configmap_cloudcore.yaml` template currently sets
only `enable` for router, so omitted address, port, and timeout fields fall back
to the defaults above. Restart CloudCore after changing its configuration.

### Exposing the Router HTTP Port

The Helm Service template (`templates/service_cloudcore.yaml`) and legacy
`build/cloud/08-service.yaml.example` do **not** expose port `9443`.

- When `cloudCore.hostNetWork` is `true` (the chart default), the router listener
  is reachable directly on the CloudCore host's address at port `9443` (subject
  to host firewall rules).
- When CloudCore runs on a pod network or the caller is outside the cluster,
  create a dedicated Service or use `kubectl port-forward`:

```yaml
apiVersion: v1
kind: Service
metadata:
  name: cloudcore-router
  namespace: kubeedge
spec:
  type: ClusterIP # NodePort or LoadBalancer for callers outside the cluster
  selector:
    k8s-app: kubeedge
    kubeedge: cloudcore
  ports:
    - name: router
      port: 9443
      targetPort: 9443
```

Verify the selector matches the labels of the running CloudCore pods.

### EdgeCore Configuration

On every edge node whose applications will be visited, enable `serviceBus` in
`/etc/kubeedge/config/edgecore.yaml` (or the configuration file used to launch
EdgeCore):

```yaml
modules:
  edgeHub:
    enable: true
  serviceBus:
    enable: true
    server: 127.0.0.1
    port: 9060
    timeout: 60
```

Restart EdgeCore after changing the configuration.

`serviceBus.port` (`9060` by default) is EdgeCore ServiceBus's **own local HTTP
listener**, used when ServiceBus acts as a *source* (for example, an edge service
calling cloud APIs). It is not the destination port for `rest -> servicebus`.
In the cloud-to-edge direction, ServiceBus makes outbound HTTP requests to the
application port defined by the target `RuleEndpoint`'s `service_port` property.

### Edge Application Network Requirements

For `rest -> servicebus`, EdgeCore ServiceBus always dials
`<protocol>://127.0.0.1:<service_port><path>`. It does **not** dial Kubernetes Pod
IPs or ClusterIP Services directly.

Assuming EdgeCore runs on the edge host (standard `keadm` deployment), the target
application is reachable when it is:

- a host process listening on `127.0.0.1:<service_port>` or
  `0.0.0.0:<service_port>`;
- a container running with `hostNetwork: true`;
- a container using `hostPort: <service_port>` so that port is bound on the host;
- behind a small host-local proxy or sidecar listening on `127.0.0.1` and
  forwarding to local pods.

If EdgeCore itself runs inside an isolated container network namespace, its
`127.0.0.1` refers to that container; host networking or explicit port mapping is
required for it to reach host or pod endpoints.

`protocol` is an optional string in the ServiceBus `RuleEndpoint` `properties`
map. When omitted it defaults to `http`. Setting `"protocol": "https"` causes
edge ServiceBus to use HTTPS with `InsecureSkipVerify: true` for the local call.

## API and Rule Definition

### RuleEndpoint and Rule Examples

Create `RuleEndpoint` objects before `Rule` objects. Rules resolve their source
and target endpoints from an in-memory map populated by `RuleEndpoint` events, and
the optional admission webhook also rejects rules whose endpoints do not exist.

```yaml
apiVersion: rules.kubeedge.io/v1
kind: RuleEndpoint
metadata:
  name: task-rest-source
  namespace: default
spec:
  ruleEndpointType: "rest"
  properties: {}
---
apiVersion: rules.kubeedge.io/v1
kind: RuleEndpoint
metadata:
  name: playcheck-servicebus
  namespace: default
spec:
  ruleEndpointType: "servicebus"
  properties:
    service_port: "18080"
```

```yaml
apiVersion: rules.kubeedge.io/v1
kind: Rule
metadata:
  name: task-playcheck
  namespace: default
spec:
  source: "task-rest-source"
  sourceResource:
    path: "/task/playcheck"
  target: "playcheck-servicebus"
  targetResource:
    path: "/api/v1/playcheck"
```

Apply them in order:

```bash
kubectl apply -f task-endpoints.yaml
kubectl apply -f playcheck-rule.yaml
```

Important field semantics:

- `Rule.spec.sourceResource.path` is the path prefix registered on the cloud
  router listener. Keep it static and unique among rules in the namespace.
- `Rule.spec.targetResource.path` is the HTTP path appended to
  `127.0.0.1:<service_port>` on the edge node.
- `metadata.namespace` of the Rule is the `<namespace>` segment in the router
  call URL. It does not need to equal the namespace of the application workload.
- Node selection is **not** part of a `rest -> servicebus` rule; it is supplied by
  the `<node_name>` segment of each incoming HTTP URL.

### Calling Convention

```text
Method: <HTTP method supported by edge app, e.g. GET, POST, PUT, DELETE>
URL:    http://<router-endpoint>:9443/<node_name>/<rule_namespace>/<source_path>
Body:   Application-specific payload
```

For the example rule and an application listening on host port `18080`:

```bash
curl -sS -X POST \
  'http://<router-endpoint>:9443/edge-node-a/default/task/playcheck?requestId=req-42' \
  -H 'Content-Type: application/json' \
  -d '{"taskId":"task-123","args":{"value":10}}'
```

The edge application receives:

```text
POST /api/v1/playcheck?requestId=req-42
Content-Type: application/json
Host: 127.0.0.1:18080

{"taskId":"task-123","args":{"value":10}}
```

Do not append extra path segments after `<source_path>`: `Rest.Forward` computes
`param` by stripping the rule path from the URI remainder and then appends it
after `?`, so extra path suffixes become malformed query strings. Pass structured
arguments in the request body or in query parameters.

Avoid `:` characters in `targetResource.path` and query values because edge
ServiceBus splits the internal resource string with `strings.Split(resource, ":")`
and rejects resources that do not split into exactly two parts.

### Response and Error Semantics

| Condition | HTTP status returned to cloud caller | Body / notes |
| --- | --- | --- |
| Edge application responds | Application's status code | Application headers and response body are returned. |
| Edge app port unreachable / local HTTP error | `404` | `"error to call service"` (constructed by edge ServiceBus). |
| Edge resource format invalid or malformed request | `400` | Error description from edge ServiceBus. |
| Edge node not connected to this CloudCore replica, offline, or slow response | `408` after `restTimeout` | `"wait to get response time out"`; message is not durably retried. |
| Response body exceeds 5,000,000 bytes | Application's status code | Response body is truncated to 5,000,000 bytes by `io.LimitReader`. |
| Request body exceeds 12 MiB | `400` | Enforced by `http.MaxBytesReader` in the router listener. |

## Visiting Multiple Apps and Multiple Edge Nodes

### One Rule for Many Nodes

Because `<node_name>` comes from the URL rather than from `Rule.spec`, a single
`rest -> servicebus` rule can reach the same application port and target path on
any connected edge node:

```bash
curl -X POST http://<router>:9443/edge-node-a/default/task/playcheck -d '...'
curl -X POST http://<router>:9443/edge-node-b/default/task/playcheck -d '...'
```

Each target edge node must run an app reachable at `127.0.0.1:<service_port>`
with the rule's `targetResource.path` (or a local proxy mapping that port/path).

### Cloud-Side Fan-Out

The router handles **one node per HTTP request**; it does not fan out one call to
a set of nodes. A caller that wants to dispatch a task to several edge nodes
should discover target node names (for example via a Kubernetes client listing
nodes with label `node-role.kubernetes.io/edge`) and issue concurrent HTTP
requests.

Example using Python from a cloud-side service:

```python
from concurrent.futures import ThreadPoolExecutor
import requests

ROUTER = "http://cloudcore-router:9443"

def send_task(node_name: str):
    resp = requests.post(
        f"{ROUTER}/{node_name}/default/task/playcheck",
        json={"taskId": "task-123", "args": {"value": 10}},
        timeout=20,
    )
    return node_name, resp.status_code, resp.text

target_nodes = ["edge-node-a", "edge-node-b", "edge-node-c"]
with ThreadPoolExecutor(max_workers=len(target_nodes)) as pool:
    results = list(pool.map(send_task, target_nodes))
```

Aggregate per-node results in the caller and handle node-specific failures,
timeouts, and retries there. If callers must submit one task to a dynamic group
of nodes, maintain the target-node selection and per-node result tracking in the
caller rather than relying on router rule fan-out.

### Multiple Apps on the Same Node

To visit different applications on the same edge node:

1. Expose each app on a distinct host-reachable port (for example `18080` and
   `18081`), or place a local dispatcher in front of them.
2. Create one ServiceBus `RuleEndpoint` per port and one Rule per API path, with a
   distinct `sourceResource.path` for each rule in the namespace:

   | Rule | `sourceResource.path` | `service_port` | `targetResource.path` |
   | --- | --- | --- | --- |
   | `task-playcheck` | `/task/playcheck` | `18080` | `/api/v1/playcheck` |
   | `task-streamforward` | `/task/streamforward` | `18081` | `/api/v1/streamforward` |

3. Call `.../<node>/default/task/playcheck` or
   `.../<node>/default/task/streamforward` respectively.

If a single cloud call must fan out to several local processes on one edge node,
deploy a small local task agent on that edge node as the ServiceBus target and
let that agent fan out locally.

## Asynchronous Alternative: REST to EventBus

When edge applications can subscribe to MQTT topics and do not need to return a
synchronous HTTP response through CloudCore, use a `rest -> eventbus` rule.

- Target `RuleEndpoint`: `ruleEndpointType: "eventbus"` with `properties: {}`.
- `Rule.spec.targetResource`: `{"topic": "tasks/playcheck"}`.
- Call format: the same `http://<router>:9443/<node_name>/<namespace>/<source_path>`.
- Cloud behavior: CloudHub sends `source=router_eventbus` to the specified node;
  EdgeHub routes it to the EventBus module, which publishes the body to the MQTT
  topic. Any URL remainder beyond the source path is appended to the topic.
- Response to cloud caller: HTTP `200 OK` with body `"message delivered"` once
  queued to CloudHub; the caller does **not** receive the edge application's
  result.
- Edge EventBus settings (`modules.eventBus`):
  - `enable: true` (default);
  - `mqttMode`: `2` external broker only (default), `0` internal broker only, or
    `1` both;
  - `mqttServerExternal`: external broker URL (default `tcp://127.0.0.1:1883`);
  - `mqttServerInternal`: internal broker address (default `tcp://127.0.0.1:1884`).

Use `rest -> servicebus` when synchronous application responses are required and
the edge app exposes HTTP; use `rest -> eventbus` for fire-and-forget or pub/sub
delivery. Returning results for EventBus requires a separate `eventbus -> rest`
or custom callback flow.

## Operational Constraints and Caveats

1. **Plain HTTP without built-in authentication:** the router HTTP server calls
   `ListenAndServe()` and contains a `TODO` for TLS. Do not expose port `9443` to
   untrusted networks without an authenticating reverse proxy, network policy,
   or firewall rules.
2. **Effective HTTP timeout on edge is 10 seconds:** edge ServiceBus sets
   `htc.Timeout = 10s` in `Start()`. Even if `modules.router.restTimeout` and
   `modules.serviceBus.timeout` are larger, the outbound HTTP call from edge
   ServiceBus to the edge app times out after 10 seconds. Long tasks should
   acknowledge quickly (for example with `202 Accepted` and a task ID) and report
   progress asynchronously.
3. **No ACK and no offline buffering:** messages in group `user` use the no-ACK
   queue. CloudHub only checks the node session currently attached to its local
   process and drops the message if the node is disconnected. Delivery failures
   surface to the caller only as a router timeout (`408`).
4. **CloudCore HA session locality:** in a multi-replica CloudCore deployment,
   the HTTP request to `:9443` must land on the replica that owns the target edge
   node's CloudHub session; otherwise `SessionManager.GetSession(nodeID)` fails
   locally and the call times out. Use sticky routing, direct pod targeting, or a
   routing layer that knows session ownership.
5. **Rule and RuleEndpoint modifications are ignored:**
   `DownstreamController.syncRule` and `syncRuleEndpoint` log
   `rule event type: Modified unsupported` and skip updates. When the admission
   webhook is enabled, its handlers also reject `Update` operations (with
   `failurePolicy: Fail`) and reject duplicate `sourceResource.path` values.
   To change a rule or endpoint, delete and recreate it; delete Rules before
   deleting their referenced RuleEndpoints.
6. **Creation order matters:** create `RuleEndpoint` objects before creating
   `Rule` objects so that source and target lookups succeed on insert. The router
   HTTP server starts only once a `rest` source rule has been registered.
7. **Payload size is for control messages:** requests are limited to 12 MiB by the
   router and responses to 5 MB by edge ServiceBus. Transfer large files or
   artifacts through a separate storage or streaming mechanism.

## Verification Procedure

1. Confirm CRDs and pods are running, and CloudCore logs show rule registration
   after applying endpoints and the rule.
2. On a target edge node (for example `edge-node-a`), run a test HTTP server on
   the port configured in `service_port` (for example `18080`) that responds on
   `/api/v1/playcheck`:

   ```bash
   # Example on edge node: verify app itself responds
   curl -i -X POST http://127.0.0.1:18080/api/v1/playcheck -d 'ping'
   ```
3. Confirm the edge node is connected to CloudCore and EdgeCore logs show
   `servicebus` enabled without startup errors.
4. From the cloud network that can reach port `9443`, send a test request:

   ```bash
   curl -i -X POST \
     'http://127.0.0.1:9443/edge-node-a/default/task/playcheck' \
     -H 'Content-Type: application/json' \
     -d '{"message":"123"}'
   ```
5. Expected result: the HTTP response body and status from the edge server are
   returned. For an end-to-end reference, `tests/e2e/rule/rule.go` contains
   `E2E_CREATE_RULE_3` (`rest -> servicebus`) which calls
   `http://127.0.0.1:9443/edge-node/default/ddd` against an echo server on
   `127.0.0.1:9000/url`.

If the request returns `404` from the router with `"No rule match"` or `"Request
error"`, verify that the rule namespace and source path match the URL after
`<node_name>`, and that the rule was loaded without admission or endpoint lookup
errors. If the request hangs until `408`, check that the target edge node is
connected to the specific CloudCore replica handling the HTTP request.

## Alternatives Considered

- **Kubernetes Service proxy / CloudStream:** CloudStream supports logs, exec,
  and port-forward style tunnels rather than general rule-based application
  task routing with custom cloudcore HTTP endpoints.
- **EdgeMesh:** EdgeMesh provides service discovery and load balancing for
  Kubernetes Services across cloud and edge. Prefer EdgeMesh when the caller can
  use Kubernetes Service semantics and wants replica-level load balancing; it
  uses EdgeMesh proxies rather than CloudCore's `:9443` router REST API.
- **`EdgeApplication` CRD:** manages workload placement across node groups, not
  runtime request/response invocation.
- **`rest -> eventbus`:** suitable for asynchronous MQTT-based delivery without a
  synchronous result; documented above as an alternative.

## References

- Proposal for cloud-edge custom message design and `rest -> servicebus` flow:
  `docs/proposals/cloud-edge-custom-message-design.md`
- Rule and RuleEndpoint CRD schemas:
  `pkg/apis/rules/v1/types.go`,
  `manifests/charts/cloudcore/crds/router_v1_rule.yaml`,
  `manifests/charts/cloudcore/crds/router_v1_ruleEndpoint.yaml`
- CloudCore router listener and rule handling:
  `cloud/pkg/router/listener/http.go`,
  `cloud/pkg/router/listener/message.go`,
  `cloud/pkg/router/rule/rule.go`
- CloudCore router providers:
  `cloud/pkg/router/provider/rest/rest.go`,
  `cloud/pkg/router/provider/servicebus/servicebus.go`,
  `cloud/pkg/router/provider/eventbus/eventbus.go`
- CloudHub dispatch and node session routing:
  `cloud/pkg/cloudhub/dispatcher/message_dispatcher.go`,
  `cloud/pkg/cloudhub/common/helper.go`,
  `cloud/pkg/common/messagelayer/context.go`
- EdgeCore EdgeHub, ServiceBus, and EventBus:
  `edge/pkg/edgehub/process.go`,
  `edge/pkg/servicebus/servicebus.go`,
  `edge/pkg/eventbus/eventbus.go`
- Default component configuration:
  `pkg/apis/componentconfig/cloudcore/v1alpha1/default.go`,
  `pkg/apis/componentconfig/edgecore/v1alpha2/default.go`
- Admission validation and lifecycle behavior:
  `cloud/pkg/admissioncontroller/admit_rule.go`,
  `cloud/pkg/admissioncontroller/admit_ruleendpoint.go`,
  `cloud/pkg/edgecontroller/controller/downstream.go`
- Sample manifests and end-to-end tests:
  `build/crd-samples/router/`,
  `build/crds/router/`,
  `tests/e2e/rule/rule.go`
