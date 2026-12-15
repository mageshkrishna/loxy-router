# Kubernetes

> **Unreleased.** Everything on this page is in the source but not in v0.2.0. The public Docker image doesn't have
> it, and the Helm chart isn't published yet. [Build your own image](#1-build-an-image) until the next release.

There are two ways to run LoxyRouter on Kubernetes:

| | Endpoint picker (default in the chart) | Proxy |
|---|---|---|
| You need | A gateway with [Inference Extension](https://gateway-api-inference-extension.sigs.k8s.io/) support | Nothing else |
| Clients call | The gateway | LoxyRouter's Service |
| Retries, queue, priorities | The gateway's job | LoxyRouter does them |
| Helm | `mode=endpointPicker` | `mode=proxy` |

**No gateway yet? Use proxy mode.** It is simpler, and it has more of LoxyRouter's features.

## How the endpoint picker works

<p align="center"><img src="architecture-kubernetes.svg" alt="The gateway asks LoxyRouter which pod to use, then sends the request to that pod" width="900"></p>

Some words first:

| Word | Meaning |
|---|---|
| **Gateway** | The front door: TLS, login, rate limits. For example agentgateway or Envoy Gateway |
| **HTTPRoute** | "Requests for this path go to that pool" |
| **InferencePool** | A group of model pods, and the name of the picker that chooses between them |
| **Endpoint picker (EPP)** | A service that answers "which pod?". Here, LoxyRouter |
| **ext_proc** | The gRPC protocol that Envoy-style gateways use to ask |

For each request:

1. The gateway opens a gRPC stream to LoxyRouter on port 9002 and sends the headers and the body.
2. LoxyRouter reads the model and prompt, applies [its rules](how-it-works.md), and answers with the header
   `x-gateway-destination-endpoint: 10.0.3.7:8000`. The protocol also wants the same value in the metadata `envoy.lb`.
3. The gateway sends the request to that pod.
4. The stream stays open until the answer is done. That is how LoxyRouter counts running requests.

If no pod can take the request, LoxyRouter answers 503. If the gateway limits the choice (a *subset hint*), only those pods are considered.

Your model server also receives `x-loxy-backend` and `x-loxy-route`, so its log can show why a request came to it.

## Install

You need the Gateway API and Inference Extension CRDs, a gateway that supports them, and model pods with a common label.
The [official guide](https://gateway-api-inference-extension.sigs.k8s.io/guides/) covers the first two. Skip its own picker.

### 1. Build an image

```bash
git clone https://github.com/mageshkrishna/loxy-router && cd loxy-router
docker build -t YOUR_REGISTRY/loxy-router:dev .
docker push YOUR_REGISTRY/loxy-router:dev
```

### 2. Install the chart

```bash
helm install loxy charts/loxy-router \
  --set image.repository=YOUR_REGISTRY/loxy-router --set image.tag=dev \
  --set discovery.podSelector.app=vllm-qwen \
  --set 'discovery.models={qwen}' \
  --set httpRoute.create=true --set httpRoute.gateway.name=inference-gateway
```

This creates LoxyRouter, a headless Service over your model pods, the InferencePool and an HTTPRoute.

Without a gateway:

```bash
helm install loxy charts/loxy-router \
  --set image.repository=YOUR_REGISTRY/loxy-router --set image.tag=dev \
  --set mode=proxy \
  --set discovery.podSelector.app=vllm-qwen --set 'discovery.models={qwen}'
```

### 3. Check

```bash
kubectl get pods -l app.kubernetes.io/instance=loxy          # ready = it sees a model pod
kubectl logs -l app.kubernetes.io/instance=loxy -f | grep "epp request"
```

Send a request through the gateway. A line with the chosen pod should appear. If the request works but **no line appears**,
the gateway isn't asking LoxyRouter. `failureMode: FailOpen` hides this, so use `inferencePool.failureMode=FailClose` while testing.

### Common changes

| You want | Set |
|---|---|
| Several replicas | `replicaCount=3`, `state.backend=redis`, and `redis.deploy=true` or `state.redis.addr=...` |
| Automatic scaling | `autoscaling.enabled=true`, and the same Redis settings |
| Several model servers in each pod | `discovery.ports={8000,8001}` |
| Your own headless Service | `discovery.createHeadlessService=false`, `discovery.serviceName=...` |
| Reject requests when LoxyRouter is down | `inferencePool.failureMode=FailClose` |
| Prometheus Operator | `serviceMonitor.enabled=true` |
| Timeouts, or anything else from `config.yaml` | `router.extraConfig.timeouts.stream_idle_secs=600` |

All values: [chart README](../charts/loxy-router/README.md).

### Without Helm

[`deploy/kubernetes/loxy-epp.yaml`](../deploy/kubernetes/loxy-epp.yaml) has the same objects as plain manifests. Change the
image, names, label and model first. It uses DNS discovery and one replica, so it needs no RBAC and no Redis.

## Finding pods

LoxyRouter needs a Service that selects the same pods as your InferencePool. The chart creates it. Every ready pod, with each port, becomes a server named `ip:port`.

| `discovery.mode` | How it finds pods | Good | Bad |
|---|---|---|---|
| `kubernetes` (chart default) | Watches EndpointSlices through the Kubernetes API | Drops a stopping pod within milliseconds, like the gateway | Needs permission to read EndpointSlices (the chart creates it) |
| `dns` (binary default) | Looks up a headless Service every few seconds | No API access | May pick a pod that just left. In our test this cost 1–12 failed requests per killed pod. Watching cost 0 |

**Add a short wait to your model pods**, so that they keep serving while everyone learns that they are leaving:

```yaml
lifecycle:
  preStop:
    sleep: {seconds: 8}
```

Servers listed under `backends:` can be used together with discovery. In picker mode their `url` must be an IP address.

## Scaling: one replica or many

| Needed for routing | Shared between replicas? | Why |
|---|---|---|
| Prompt hash | Not needed | Every replica computes the same answer from the same pod list |
| Loaded models, memory, queue | Not needed | Every replica reads them from the pods |
| Running requests, `max_concurrent` | **Through Redis** | A replica only knows its own requests |
| Conversation pins | **Through Redis** | Turn 2 may reach another replica |
| Learned speed, KV index, circuit breaker | No | Each replica learns by itself |

- **`state.backend: memory`**: one replica. The chart refuses more, unless you set `state.allowSplitState=true` and accept that limits are per replica.
- **`state.backend: redis`**: any number. Each request needs one atomic Redis call to claim a slot and one to free it. `max_concurrent` then holds for all replicas together.

A replica sends a heartbeat every second. After 5 silent seconds its slots are freed, so a crash doesn't block capacity.

**If Redis fails**, each replica uses its own counts and logs a warning. Traffic continues, but limits are per replica until it is back. Redis holds only short-lived data, so a single node without backups is enough. The bundled Redis is for trying things out.

Every replica checks every pod. With many of both, raise `router.polling.scrapeMs` and `router.polling.healthMs`.

## Compared with llm-d

[llm-d Router](https://github.com/llm-d/llm-d-router) is the main endpoint picker. The Inference Extension project moved its
own picker there. It has more features and a large team. Read the [comparison](comparison.md#on-kubernetes) before you choose.

## Tested with

| | |
|---|---|
| Gateway | agentgateway v1.8.1 |
| CRDs | Gateway API v1.7.0, Inference Extension v1.6.2 |
| Cluster | kind, on one machine |
| Model pods | `llm-d-inference-sim`, which imitates vLLM. **Not real GPUs** |

[What was tested, and what it found](../test/e2e/README.md).

## Limits

- The gateway must use the body mode `FULL_DUPLEX_STREAMED`. Inference Extension gateways do, since the model is in the body.
- Queueing, priorities, tenant fairness, retries and the prefill/decode split [don't work in picker mode](architecture.md#kubernetes).
- The gRPC port uses a self-signed certificate and has no login. Limit access with a NetworkPolicy.
