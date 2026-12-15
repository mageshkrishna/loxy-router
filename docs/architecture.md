# Architecture

LoxyRouter is one Go program. It answers one question for every LLM request: **which of my GPU servers should take this?**

It can give that answer in two ways:

| | Single binary (proxy) | Kubernetes (endpoint picker, [unreleased](README.md#versions)) |
|---|---|---|
| Who carries the traffic | LoxyRouter | Your inference gateway |
| What LoxyRouter does | Picks a server and forwards the request | Tells the gateway which pod to use |
| Client talks to | LoxyRouter, port 8080 | The gateway |
| Works with | Ollama and vLLM, anywhere | Model pods in a cluster, usually vLLM |
| Choose it when | You have a laptop, GPU boxes, VMs, or a simple cluster | You already run a Gateway API inference gateway |

Both use the same picking code, so a request lands on the same server for the same reason in either setup.

## Single binary

<p align="center"><img src="architecture.svg" alt="Apps send a request to LoxyRouter. It checks it, queues it if all servers are full, picks a server and streams the answer back. In the background it reads the state of every server." width="900"></p>

A request goes through four steps:

1. **Check.** If `api_keys` is set, the key must match. The body is read into memory (32 MB at most) so it can be sent again if a server fails. Fields that only a router should set are removed.
2. **Wait in line.** If any slot is free, this step takes no time. If every server is full, requests wait by priority, and tenants share each priority fairly.
3. **Pick a server.** See [How it works](how-it-works.md).
4. **Forward and stream.** Tokens are passed on as they arrive. See [Failure handling](failure-handling.md) for what happens when a server breaks.

Two loops run in the background. One checks health (every 5 s). The other reads loaded models, memory and queue length
(every 2 s). Requests never wait for these loops; they use the last known values.

## Kubernetes

<p align="center"><img src="architecture-kubernetes.svg" alt="The gateway asks LoxyRouter which pod to use, then sends the request to that pod. LoxyRouter watches pods through the Kubernetes API and can share counts through Redis." width="900"></p>

1. The client calls the gateway. The gateway finds the `InferencePool` for this route, and the pool names LoxyRouter as its endpoint picker.
2. The gateway sends the request's headers and body to LoxyRouter over gRPC (Envoy's `ext_proc` protocol).
3. LoxyRouter answers with an address, for example `10.0.3.7:8000`.
4. The gateway sends the request to that pod. The gRPC stream stays open until the answer is finished, so LoxyRouter knows how busy each pod is.

Because the gateway owns the connection to the pod, some proxy features don't apply here:

| Feature | Proxy | Endpoint picker |
|---|---|---|
| Choosing the server (all rules), `max_concurrent`, memory guard | yes | yes |
| Waiting in line, priorities, tenant fairness | yes | no, the gateway's job. If no pod has room: 503 |
| Retry on another server, circuit breaker, cut-off answers | yes | no, the gateway's job |
| Prefill/decode split | yes | no |

Setup: [Kubernetes guide](kubernetes.md).

## Supported setups

### One machine, one GPU

```mermaid
flowchart LR
    A[Apps] --> L[LoxyRouter] --> O[Ollama or vLLM]
```

There is nothing to choose between, so you gain little: priorities, limits, metrics. If you want to switch many models on one GPU, use [llama-swap](comparison.md).

### One machine, several GPUs

```mermaid
flowchart LR
    A[Apps] --> L[LoxyRouter]
    L --> O1["Ollama :11434<br/>GPU 0"]
    L --> O2["Ollama :11435<br/>GPU 1"]
    L --> O3["Ollama :11436<br/>GPU 2"]
```

Run one Ollama per GPU and put LoxyRouter in front. Ready-made files: [`examples/multi-gpu-ollama`](../examples/multi-gpu-ollama).

### Several machines, mixed engines

```mermaid
flowchart LR
    A[Apps] --> L[LoxyRouter]
    L --> O["Ollama<br/>box 1: qwen3"]
    L --> P["Ollama<br/>box 2: qwen3, gemma3"]
    L --> V["vLLM<br/>box 3: llama-3.1"]
```

This is what LoxyRouter was built for. List each server in `config.yaml`, and give vLLM servers a `models:` list.

### Behind LiteLLM

```mermaid
flowchart LR
    A[Apps] --> LL["LiteLLM<br/>keys, budgets, cloud models"]
    LL --> C["OpenAI, Anthropic, ..."]
    LL --> L["LoxyRouter<br/>which GPU?"]
    L --> G1[GPU 1]
    L --> G2[GPU 2]
```

LiteLLM decides *which provider*. LoxyRouter decides *which of your GPUs*. They work well together.

### Several LoxyRouter replicas ([unreleased](README.md#versions))

```mermaid
flowchart LR
    A[Apps or gateway] --> L1[LoxyRouter 1]
    A --> L2[LoxyRouter 2]
    L1 <-.-> R[(Redis)]
    L2 <-.-> R
    L1 --> G1[GPU 1]
    L1 --> G2[GPU 2]
    L2 --> G1
    L2 --> G2
```

Redis holds only two things: how many requests each server is running, and which server each conversation is pinned to.
Everything else is either computed the same way by every replica or read directly from the servers. Details:
[Scaling](kubernetes.md#scaling-one-replica-or-many).

### Prefill and decode on separate GPUs ([unreleased](README.md#versions), experimental)

```mermaid
flowchart LR
    A[App] --> L[LoxyRouter]
    L -- "1: read the prompt" --> P["vLLM, role: prefill"]
    L -- "2: write the answer" --> D["vLLM, role: decode"]
    P -. "KV cache over NIXL" .-> D
```

Details and limits: [Advanced routing](routing-features.md#prefilldecode-disaggregation).

## Supported platforms

| | Supported |
|---|---|
| Release binaries | Linux amd64 and arm64, macOS Intel and Apple Silicon, Windows amd64 |
| Docker image | **linux/amd64 only**. On arm64, use the binary or build the image yourself |
| Build from source | Go 1.26 |
| Model servers | Ollama and vLLM. Others, such as llama.cpp or SGLang, aren't supported yet ([why](limits.md#model-servers)) |
| Gateways (endpoint picker) | Tested with agentgateway v1.8.1. Others that support the Inference Extension should work but are untested |
| GPUs | Any that your model server supports. LoxyRouter never touches the GPU |

## Inside the code

Everything is one Go package, one topic per file. A good reading order is top to bottom.

| File | Job |
|---|---|
| `main.go` | Starts everything and shuts it down in order |
| `proxy.go` | The path of one HTTP request |
| `request.go`, `sanitize.go` | Read model, priority and conversation from a request; remove router-only fields |
| `gate.go` | The waiting line: priorities, tenant fairness, limits |
| `scheduler.go` | Picks the server: rule order, score, slot |
| `prefix.go` | Same prompt start, same server |
| `kvevents.go`, `kvindex.go`, `kvpick.go`, `tokenize.go` | Exact KV-cache routing; LoRA filter (in `kvpick.go`) |
| `backend.go`, `breaker.go` | One server's state; health loop; resting a failing server |
| `upstream.go` | Talks to servers: headers, stale connections, silence timer |
| `scraper.go`, `state.go` | Read models, memory and queue from servers |
| `disagg.go` | Prefill/decode in two calls |
| `epp.go`, `epp_config.go` | gRPC endpoint picker |
| `discovery.go`, `discovery_k8s.go` | Find pods through DNS or the Kubernetes API |
| `cluster.go`, `conversation.go` | Shared state in Redis; conversation pins |
| `auth.go`, `status.go`, `metrics.go`, `logger.go`, `env.go`, `config.go`, `plugin.go` | Small supporting parts |

## Why it is built this way

| Choice | Reason | Cost |
|---|---|---|
| One binary, nothing else required | Easy to start, few things to break | One replica unless you add Redis |
| Read state from the servers | Standard Ollama and vLLM work unchanged | State is up to 2 s old, so LoxyRouter also counts its own running requests |
| Keep the whole request body in memory | It can be sent again when a server fails | 32 MB limit, and memory use grows with large requests |
| Claim a slot atomically before sending | `max_concurrent` is never exceeded by a race | A pick sometimes has to be repeated |
| Every preference falls back to the shortest wait | A missing signal never causes an error | Routing quality can drop without you noticing. Watch `scheduler_route_decisions_total` |
| Redis failure falls back to local counts | Traffic keeps flowing | Limits are per replica until Redis is back |
