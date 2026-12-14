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

# How many requests may wait per priority before new ones get a fast 503.
queue:
  interactive: 50
  batch: 200
  background: 100

timeouts:
  response_header_secs: 120      # max wait for backend headers (must exceed a cold load)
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
`scheduler_backend_per_token_ms`, `scheduler_backend_vram_used_pct`, `scheduler_requests_total`.

## Running in production

- **One instance.** State lives in memory. Run a single LoxyRouter behind your load balancer.
- **TLS in front.** LoxyRouter speaks plain HTTP; put nginx, Caddy or a cloud LB in front.
- **Set `api_keys`** as soon as it's reachable beyond localhost.
- **Graceful shutdown.** On SIGTERM it stops accepting requests and drains streams for `shutdown_secs`.
- **Capacity.** Set `max_concurrent` to each backend's real limit (Ollama GPU ≈ 4–8, vLLM A100 ≈ 30–50, CPU ≈ 1–2).
  When all backends are full, requests wait in priority order, then get a fast 503.
