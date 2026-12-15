# Limits

What LoxyRouter can't do, and the numbers built into it. Read this before you rely on it.

## Behaviour that may surprise you

### List the models of vLLM servers

vLLM serves one model. LoxyRouter doesn't check which one: a vLLM server **without a `models:` list is assumed to serve
every model**. With two vLLM servers running different models, requests can go to the wrong one and get a 404.

```yaml
backends:
  - {name: a, url: "http://10.0.0.1:8000", type: vllm, models: [qwen]}
  - {name: b, url: "http://10.0.0.2:8000", type: vllm, models: [llama]}
```

### Model lists come from one server

`GET /v1/models` and `GET /api/tags` aren't combined. They are forwarded to one server like any other request:

| Your config | Answer |
|---|---|
| Every server has a `models:` list | **503**, because the request names no model and so matches no server |
| Some servers have no list | The models of *one* of those servers. It can be a different one each time |

Apps that read the list to fill a menu, such as Open WebUI, are affected. It works well when all servers have the same
models and no `models:` list. Otherwise enter model names by hand in the app.

The same goes for `POST /api/pull` and `/api/delete`: they reach one server, not all of them. Run those on each server.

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

## What is proven and what isn't

| Claim | Evidence |
|---|---|
| Model-aware and prompt-aware routing help | Measured on real GPUs ([benchmarks](benchmarks.md)) |
| LoRA routing helps the median, but made the slowest requests slower | Measured on 2 GPUs |
| Exact KV routing is better than the hash | **Not shown.** No difference with 2 GPUs |
| Prefill/decode works | Protocol checked with a simulator. **Never run on real GPUs** |
| Kubernetes mode works | Tested on a local cluster with simulated model pods and one gateway |
| Large fleets | **Not tested.** The largest test had 4 GPUs |

## Not planned

Cloud providers, budgets and virtual keys (use LiteLLM), starting and stopping model servers (use llama-swap),
choosing a model from the content of the prompt. See [Comparison](comparison.md).
