# LoxyRouter Helm chart

Installs LoxyRouter as an endpoint picker for an inference gateway (default) or as a plain HTTP proxy. The
[Kubernetes guide](../../docs/kubernetes.md) explains both.

> The chart isn't published yet, and its default image (v0.2.0) has no endpoint picker, discovery or Redis support. Install from
> this folder with [your own image](../../docs/kubernetes.md#1-build-an-image).

```bash
helm install loxy charts/loxy-router \
  --set image.repository=YOUR_REGISTRY/loxy-router --set image.tag=dev \
  --set discovery.podSelector.app=vllm-qwen --set 'discovery.models={qwen}'
```

## What it creates

| Object | When |
|---|---|
| Deployment, Service, ConfigMap | always |
| ServiceAccount | `serviceAccount.create` |
| Role to read EndpointSlices | `discovery.mode=kubernetes` |
| Headless Service over your model pods | `discovery.createHeadlessService` |
| InferencePool | `mode=endpointPicker` and `inferencePool.create` |
| HTTPRoute | `httpRoute.create` |
| Redis (one node) and its Secret | `redis.deploy`, a password |
| HorizontalPodAutoscaler | `autoscaling.enabled` |
| PodDisruptionBudget | more than one replica |
| ServiceMonitor | `serviceMonitor.enabled` |

## Values you are likely to change

| Value | Default | Meaning |
|---|---|---|
| `mode` | `endpointPicker` | or `proxy` |
| `replicaCount` | `1` | More than 1 needs `state.backend=redis` |
| `image.repository`, `image.tag` | public image, v0.2.0 | Set both, see above |
| `discovery.podSelector` | `app: vllm-qwen` | Labels of your model pods |
| `discovery.ports` | `[8000]` | Model server ports on each pod |
| `discovery.type` | `vllm` | or `ollama` |
| `discovery.models` | any | Names of the served models |
| `discovery.maxConcurrent` | `0` | Requests per pod. 0 = 20 for vLLM |
| `discovery.mode` | `kubernetes` | or `dns` |
| `inferencePool.failureMode` | `FailOpen` | `FailClose` rejects requests when LoxyRouter is down |
| `httpRoute.create`, `httpRoute.gateway.name` | `false`, `inference-gateway` | |
| `endpointPicker.fallbacks` | `0` | Keep 0 for agentgateway |
| `state.backend` | `memory` | `redis` for several replicas |
| `state.redis.addr` | | Your Redis. Or `redis.deploy=true` to try it out |
| `state.redis.existingSecret` | | Secret with the Redis password |
| `autoscaling.enabled` | `false` | 2 to 10 replicas at 70% CPU |
| `router.prefixRouting`, `router.queue`, `router.polling`, `router.tenants`, `router.kvEvents`, `router.loraRouting` | | As in [Configuration](../../docs/configuration.md) |
| `router.backends` | `[]` | Extra servers, not discovered |
| `router.extraConfig` | `{}` | Anything else from `config.yaml`, for example `timeouts` or `api_keys` |

`router.extraConfig` ends up in a ConfigMap, which isn't secret. Think about this before you put `api_keys` there.

All values, with comments: [`values.yaml`](values.yaml).

## Combinations the chart refuses

It stops with an explanation when: there are several replicas without Redis, Redis is chosen without an address, or there is nothing to route to.
