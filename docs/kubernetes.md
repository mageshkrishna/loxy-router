# Kubernetes: LoxyRouter as an endpoint picker

On Kubernetes, inference traffic increasingly goes through a **gateway**
(Envoy Gateway, kgateway, agentgateway, Istio, GKE Gateway) that implements the
[Gateway API Inference Extension](https://gateway-api-inference-extension.sigs.k8s.io/).
The gateway doesn't decide which model-server pod gets a request. It asks a
small service, the **endpoint picker (EPP)**.

LoxyRouter can be that picker. The gateway keeps doing TLS, auth, rate limits
and routing rules; LoxyRouter makes the placement decision it already makes
as a proxy: warm model, prompt-cache owner, KV-cache headroom, load.

```
client ──► Gateway ──(1) "which pod?" over gRPC──► LoxyRouter (EPP)
              │      ◄─(2) "10.0.3.7:8000" ────────┘
              └──(3) request ──► vLLM pod 10.0.3.7
```

## What you get over the default picker

| | Default picker | LoxyRouter |
|---|---|---|
| Prompt-aware routing (same prefix → same pod's cache) | prefix plugin | ✅ rendezvous hashing with a load bound |
| Model-aware routing (avoid cold loads) | — | ✅ |
| KV-cache / VRAM guard | ✅ | ✅ (90%) |
| Conversation pinning (`X-Conversation-Id`) | — | ✅ |
| Learns per-pod token speed | — | ✅ |
| Hard per-pod concurrency cap | — | ✅ `max_concurrent` |
| Needs Kubernetes API access | yes (watches pods) | no (resolves a headless Service) |
| Same binary also runs outside Kubernetes | — | ✅ |

## How it plugs in

1. **InferencePool** names LoxyRouter in `endpointPickerRef`.
2. For each request the gateway opens an Envoy **ext_proc** gRPC stream to
   LoxyRouter on port **9002** and streams it the headers and body.
3. LoxyRouter reads the model and prompt from the body, runs the scheduler and
   answers with the header **`x-gateway-destination-endpoint: <ip>:<port>`**
   (and the same value in dynamic metadata `envoy.lb`), as the protocol requires.
4. The stream stays open until the response finishes, so LoxyRouter knows how
   many requests each pod is serving. That count feeds load-aware routing.
5. If no pod can take the request it answers **503** directly. If the gateway
   sends a subset hint (`envoy.lb.subset_hint`), only those pods are considered.

LoxyRouter also adds `x-loxy-backend` and `x-loxy-route`
(`prefix`, `affinity`, `score`, `plugin`) to the upstream request, so your
model server's access log shows why each request landed there.

### Finding pods

Give LoxyRouter a Service with the same selector as your InferencePool. Two modes:

| `discovery.mode` | How | Trade-off |
|---|---|---|
| `kubernetes` (Helm default) | Watches the Service's EndpointSlices through the API | A terminating pod is dropped within milliseconds, the same moment the gateway drops it. Needs RBAC to read endpointslices (the chart creates it). |
| `dns` (binary default) | Re-resolves a headless Service every `interval_secs` | No API access, but for up to one interval it can pick a pod the gateway already dropped. On kind this cost 1–12 failed requests per pod kill; the watch cost 0. |

Every ready pod IP × port becomes a backend (`ip:port`), and LoxyRouter scrapes
each pod's vLLM `/metrics` as usual.

**Tip for model pods:** add a short `preStop` sleep (e.g.
`lifecycle: {preStop: {sleep: {seconds: 8}}}`) so a pod keeps serving its
in-flight requests while it is being removed from the endpoints.

### Tested with

agentgateway v1.8.1 on kind, Gateway API v1.7.0, Inference Extension v1.6.2,
`llm-d-inference-sim` pods. See [`test/e2e`](../test/e2e/README.md) for the
scenarios (prefix stickiness, spreading, conversation pinning, killing model
pods, killing a LoxyRouter replica, Redis outage) and what they caught.

## Install with Helm (recommended)

```bash
helm install loxy oci://ghcr.io/mageshkrishna/charts/loxy-router \
  --set discovery.podSelector.app=vllm-qwen \
  --set discovery.models={qwen} \
  --set httpRoute.create=true --set httpRoute.gateway.name=inference-gateway
```

That creates LoxyRouter, a headless Service over your vLLM pods, the
InferencePool (pointing at LoxyRouter) and an HTTPRoute. Common switches:

| You want | Set |
|---|---|
| Several replicas / autoscaling | `replicaCount=3` or `autoscaling.enabled=true`, plus `state.backend=redis` and `redis.deploy=true` (or `state.redis.addr=...`) |
| Plain HTTP proxy, no gateway | `mode=proxy` |
| Several model servers per pod | `discovery.ports={8000,8001}` |
| Existing headless Service | `discovery.createHeadlessService=false`, `discovery.serviceName=...` |
| Reject instead of fallback when LoxyRouter is down | `inferencePool.failureMode=FailClose` |
| Prometheus Operator | `serviceMonitor.enabled=true` |

All values are documented in [`charts/loxy-router/values.yaml`](../charts/loxy-router/values.yaml).

## Deploy with plain manifests

Prerequisites: a Gateway implementation with Inference Extension support, and
the Gateway API + Inference Extension CRDs installed. Follow the
[getting started guide](https://gateway-api-inference-extension.sigs.k8s.io/guides/)
up to "deploy the InferencePool", then use LoxyRouter instead of the default
picker:

```bash
# edit names, the pod label (app: vllm-qwen) and models first
kubectl apply -f deploy/kubernetes/loxy-epp.yaml
```

That manifest creates:

| Object | Purpose |
|---|---|
| `Service vllm-qwen-pods` (headless) | how LoxyRouter finds the vLLM pods |
| `ConfigMap loxy-epp-config` | LoxyRouter config with `endpoint_picker` + `discovery` |
| `Deployment loxy-epp` | LoxyRouter, ports 9002 (gRPC), 9003 (health), 8080 (metrics) |
| `Service loxy-epp` | what the InferencePool points at |
| `InferencePool vllm-qwen` | the pool, with `endpointPickerRef: loxy-epp:9002` |
| `HTTPRoute llm-route` | sends gateway traffic to the pool |

Check it:

```bash
kubectl logs deploy/loxy-epp | grep "epp request"
kubectl port-forward svc/loxy-epp 8080 && curl -s localhost:8080/metrics | grep route_decisions
```

## Config

```yaml
listen: ":8080"
endpoint_picker:
  enabled: true
  grpc_port: 9002      # default 9002
  health_port: 9003    # default 9003, plaintext, services "liveness" and "readiness"
  tls: true            # default true: self-signed cert, as gateways expect
  fallbacks: 0         # next-best endpoints after the pick; 0 for agentgateway (rejects lists)
discovery:
  mode: kubernetes     # watch EndpointSlices (needs RBAC); or dns
  service: vllm-qwen-pods.default.svc.cluster.local
  ports: [8000]        # the InferencePool's targetPorts; several = several backends per pod
  type: vllm
  models: ["qwen"]     # empty = accepts any model
  interval_secs: 5
state:
  backend: memory      # or redis, for several replicas (see Scaling)
```

`backends:` entries still work alongside discovery. Their `url` must use an IP
address, because the gateway sends traffic to the `ip:port` LoxyRouter names.

## Scaling: one replica or many

What each piece of routing needs when several LoxyRouters run side by side:

| Routing input | Shared state needed? | Why |
|---|---|---|
| Prompt-aware (prefix) routing | **No** | Rendezvous hashing: every replica computes the same owner from the same pod list. |
| Model warmth, KV-cache %, queue depth | **No** | Scraped from the model servers, which every replica sees. |
| Inflight counts / `max_concurrent` | **Yes** | Each replica only knows its own requests. |
| Conversation pinning | **Yes** | Turn 2 may reach a replica that never saw turn 1. |

So there are two modes, chosen by `state.backend` (or `-state`, or
`LOXY_STATE_BACKEND`):

- **`memory`** (default): one replica, no dependencies. The Helm chart refuses
  `replicaCount > 1` in this mode unless you set `state.allowSplitState=true`.
- **`redis`**: any number of replicas. Each request does one atomic Redis call
  to claim a slot (a Lua script sums every live replica's count, so
  `max_concurrent` is a cluster-wide cap) and one to release it. Replicas
  heartbeat every second; a replica silent for 5 s is treated as dead and its
  slots are freed, so a crash can't leak capacity. Other replicas' load is
  synced every 250 ms for scoring.

If Redis goes away, LoxyRouter keeps routing with local counts (fail open)
and logs a warning, so a Redis outage lowers routing quality but never stops
traffic. Redis holds only short-lived state; a plain single node is fine.

Also worth knowing at scale: every replica health-checks and scrapes every
pod. With many replicas and many pods, raise `polling.scrape_ms` and
`polling.health_ms`.

## Requirements and limits

- **Body mode.** The gateway must run ext_proc with request body mode
  `FULL_DUPLEX_STREAMED`. This is what Inference Extension gateways use, since
  the model and prompt are in the body.
- **Readiness** turns `SERVING` once at least one model-server pod passes its
  health check.
- **Per-replica learning.** Token-speed history (the EWMA) is learned by each
  replica on its own; it converges quickly and isn't shared.
