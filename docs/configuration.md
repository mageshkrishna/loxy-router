# Configuration

LoxyRouter works with zero config: it finds Ollama on `localhost:11434–11437`.
For anything else, pass a YAML file: `./loxy-router -config config.yaml`.

## Full example

```yaml
listen: ":8080"

backends:
  - name: ollama-gpu
    url: "http://localhost:11434"
    type: ollama                 # "ollama" (default) or "vllm"
    vram_total_mb: 24576         # enables the VRAM guard for Ollama
    max_concurrent: 8            # hard cap; 0 = auto-size from free VRAM
    models: [llama3.2:1b]        # which models this backend serves (empty = any)

  - name: vllm-a100
    url: "http://gpu-box:8000"
    type: vllm                   # VRAM/KV/queue read from vLLM's /metrics
    max_concurrent: 32

# Send requests that share a prompt start to the GPU that already cached it.
# On by default — this block is only needed to tune it.
prefix_routing:
  disabled: false
  bytes: 1024                    # how much of the prompt identifies it
  max_load_skew: 4               # skip the cache hit if that GPU has this many
                                 # more requests than the least-busy one

# Inbound auth: required on /v1, /api and /status when set.
# ALWAYS set this if LoxyRouter is reachable beyond localhost.
api_keys: ["sk-your-secret"]

# Outbound auth: the key LoxyRouter sends to backends (e.g. vLLM --api-key).
# The client's Authorization header is stripped, so client keys never leak.
backend_api_key: "backend-shared-secret"

# How many requests may wait per priority before new ones get a fast 429.
queue:
  interactive: 50
  batch: 200
  background: 100
  max_wait_secs: 300             # longest a request may queue, then 429; negative = no limit

timeouts:
  response_header_secs: 120      # max wait for backend headers (must exceed a cold load)
  stream_idle_secs: 300          # longest silence inside a response, first token included; negative = no limit
  shutdown_secs: 30              # graceful drain window on SIGTERM
```

No config file? Point it at backends with an env var:
`SCHEDULER_BACKENDS=http://host1:11434,http://host2:11434 ./loxy-router`

## Kubernetes (endpoint picker + discovery)

`endpoint_picker:` lets a Gateway API inference gateway ask LoxyRouter which pod
should serve each request (gRPC on 9002). `discovery:` finds model-server pods by
resolving a headless Service. Both are off unless set. Full guide and manifest:
[kubernetes.md](kubernetes.md).

## Request headers

| Header | Effect |
|---|---|
| `X-Priority: interactive \| batch \| background` | Queue tier when every backend is full (default `interactive`) |
| `X-Conversation-Id: <id>` | Pin a conversation to one backend. Optional — prefix routing already keeps chats together |

## Endpoints

| Endpoint | Auth | Purpose |
|---|---|---|
| `POST /v1/*` | yes | OpenAI-compatible proxy |
| `POST /api/*` | yes | Ollama-native proxy |
| `GET /status` | yes | Live state of every backend |
| `GET /metrics` | no | Prometheus metrics |
| `GET /health` | no | Liveness probe |

Useful metrics: `scheduler_route_decisions_total{reason}` (which rule placed each request),
`scheduler_backend_per_token_ms`, `scheduler_backend_vram_used_pct`, `scheduler_requests_total`,
`scheduler_backend_tripped` (1 while a backend is resting after repeated failures).

## When a backend fails

| What happens | What LoxyRouter does |
|---|---|
| Refuses the connection | Tries the next backend, and marks this one down until a health check passes |
| Sends no headers within `response_header_secs` | Tries the next backend. After 3 failures in a row, rests this one for 15 s, then tests it with one request |
| Had closed an idle connection | Retries on a fresh connection. Not counted as a failure |
| Dies or goes silent mid-answer | Sends an error event (streams only) and drops the client's connection, so a cut-off answer can't pass for a complete one. Not retried: the client already has part of it |
| Answers with a 4xx or 5xx | Passes it on |
| Every backend is resting | Uses them anyway |

Status codes from LoxyRouter itself: **429** with `Retry-After` when the queue is full or the wait
too long, **503** when no backend can serve the model, **400** for a body it can't check, **413** above 32 MB.

`Cookie`, `Proxy-*` and per-connection headers are not forwarded to backends.

## Running in production

- **One instance.** State lives in memory. Run a single LoxyRouter behind your load balancer.
- **TLS in front.** LoxyRouter speaks plain HTTP; put nginx, Caddy or a cloud LB in front.
- **Set `api_keys`** as soon as it's reachable beyond localhost.
- **Graceful shutdown.** On SIGTERM it stops accepting requests and drains streams for `shutdown_secs`.
- **Capacity.** Set `max_concurrent` to each backend's real limit (Ollama GPU ≈ 4–8, vLLM A100 ≈ 30–50, CPU ≈ 1–2).
  When all backends are full, requests wait in priority order, then get a 429 with `Retry-After`.
