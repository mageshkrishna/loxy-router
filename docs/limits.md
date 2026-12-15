# Limits

What to know when you plan a setup, and the numbers built into LoxyRouter.

## Good to know

### List the models of vLLM servers

vLLM serves one model. LoxyRouter doesn't check which one: a vLLM server **without a `models:` list is assumed to serve
every model**. With two vLLM servers running different models, requests can go to the wrong one and get a 404.

```yaml
backends:
  - {name: a, url: "http://10.0.0.1:8000", type: vllm, models: [qwen]}
  - {name: b, url: "http://10.0.0.2:8000", type: vllm, models: [llama]}
```

### Pulling and deleting models reaches one server

`POST /api/pull` and `/api/delete` go to one server, not all of them. Run them on each server directly.

Model lists (`GET /v1/models`, `GET /api/tags`) *are* combined from all servers. In gateway mode, the gateway sends these
requests to one pod, so there you see the list of that pod.

### Queueing looks at all servers together

Requests wait only when **every** server is full. If all servers *for one model* are full while another server has room,
a request for the full model isn't queued: it gets an immediate **503**. This happens when models are split between
servers. Clients should retry after a short wait.

### Per-replica features

With several replicas, the server limits and conversation pins are shared through Redis. These are **not** shared:
queues, tenant fairness and `max_inflight`, learned speed, the circuit breaker, and the KV index.

## Model servers

Ollama and vLLM only. LoxyRouter needs to know which models are loaded and how busy a server is. Ollama reports it in
`/api/ps` and vLLM in `/metrics`. Other servers have other formats, or none.

## What each mode can't do

| | Doesn't support |
|---|---|
| Proxy | TLS (put nginx, Caddy or a load balancer in front), rate limits per client, WebSockets |
| Endpoint picker | Queueing, priorities, tenant fairness, retries, circuit breaker, prefill/decode |
| Prefill/decode | Discovered pods, engines other than vLLM, paths other than `/v1/chat/completions` and `/v1/completions` |
| Exact KV routing | Ollama. Requests with images, audio, video or `cache_salt` use the hash instead |
| Config | Changes need a restart. Only discovered pods change while running |

## Fixed numbers

These can't be configured. They are constants in the source.

| What | Value | Where |
|---|---|---|
| Largest request body | 32 MB | `request.go` |
| Memory guard | 90% | `scheduler.go` |
| Assumed time to load a model | 25 s | `scheduler.go` |
| Assumed answer length for scoring | 256 tokens | `scheduler.go` |
| Conversation pin lifetime | 10 minutes after last use | `main.go` |
| Connect timeout | 5 s | `proxy.go` |
| Failures before a rest, length of the rest | 3, 15 s | `breaker.go` |
| Lost KV events before a server's view is dropped | 256 | `kvevents.go` |
| Replica counts as dead after | 5 s | `cluster.go` |
| Redis call timeout | 200 ms | `cluster.go` |

Everything else is in [Configuration](configuration.md).

## Out of scope

Cloud providers, budgets and virtual keys (use LiteLLM), starting and stopping model servers (use llama-swap),
choosing a model from the content of the prompt. See [Comparison](comparison.md).
