# HTTP API

LoxyRouter has no API of its own for LLM calls. It forwards the OpenAI, Ollama and other paths to your servers.

## Endpoints

Port 8080 by default (`listen`).

| Path | Needs a key* | What it does |
|---|---|---|
| `GET /v1/models`, `GET /api/tags` | yes | Models of all servers that are up, each listed once. `/api/tags` asks only Ollama servers |
| `/v1/*` | yes | Forwarded: `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, ... |
| `/api/*` | yes | Forwarded: `/api/chat`, `/api/generate`, ... |
| `GET /status` | yes | State of every server, as JSON |
| `GET /metrics` | no | [Prometheus metrics](monitoring.md) |
| `GET /health` | no | `{"status":"ok"}` while the process runs. It says nothing about your servers |

\* Only if `api_keys` is set. Send it as `Authorization: Bearer <key>`.

Any method and any path below `/v1/` and `/api/` is forwarded. Whether it works depends on the chosen server. For example,
`/v1/messages` (Anthropic format) needs an engine version that supports it, and `/api/*` works only on Ollama, so it
fails if the request lands on a vLLM server.

The model is read from `"model"` in the JSON body. A request without one can only go to servers that have no `models:` list.

**Model lists** show only what LoxyRouter would route: if a server has a `models:` list, its other models are hidden. A
server that doesn't answer within 5 seconds is left out. If none answers, the result is 503.

In endpoint-picker mode there are two more ports: 9002 (gRPC, for the gateway) and 9003 (gRPC health checks).

## Request headers

All optional.

| Header | Values | Effect |
|---|---|---|
| `X-Priority` | `interactive` (default), `batch`, `background` | Order in the queue when all servers are full. Running requests are never interrupted |
| `X-Conversation-Id` | any text | Send each turn to the same server |
| `X-Tenant` | any text, up to 128 characters | Fair sharing between tenants. The name can be changed with `tenants.header` |
| `X-Request-Id` | any text | Passed on. Created if missing for prefill/decode requests |

## What is changed on the way

| | |
|---|---|
| Body | Passed on byte for byte, except that KV transfer fields (`kv_transfer_params`, `bootstrap_host`, ...) are [removed](security.md#kv-transfer-fields). Prefill/decode mode adds its own |
| `Authorization` | Replaced if the server has a key in the config. **Otherwise the client's header is passed on** |
| `Cookie`, `Proxy-Authorization` | Removed |
| `Connection` and other per-connection headers | Removed |
| All other headers | Passed on |
| Response | Passed on and streamed at once |

The gateway mode adds `x-loxy-backend` and `x-loxy-route` to the request, so you can see the decision in your model server's log.

## Status codes

From LoxyRouter itself, with a body like `{"error":"no available backend"}`:

| Code | Meaning | What the client should do |
|---|---|---|
| 400 | The body couldn't be checked for router-only fields. In gateway mode, also: it contains one | Fix the request |
| 401 | Key missing or wrong | Fix the key |
| 413 | Body over 32 MB | Send less |
| 429 | All servers busy, and the queue is full or the wait was too long. Has `Retry-After` | Wait, then retry |
| 503 | No server can take it: unknown model, all down, or [all servers of this model full](limits.md#queueing-looks-at-all-servers-together) | Check `/status`, or retry |

Before v0.3.0, overload was a 503. Every other code comes from your model server.

A response that starts with 200 can still [fail halfway](failure-handling.md#a-cut-off-answer-must-look-cut-off).

## `GET /status`

```json
{
  "gate": {
    "max_inflight": 36,
    "inflight": 7,
    "queued": {"interactive": 0, "batch": 0, "background": 0}
  },
  "backends": [
    {
      "name": "gpu-1",
      "url": "http://10.0.0.1:11434",
      "type": "ollama",
      "status": "up",
      "warm": true,
      "loaded_models": ["llama3.2:1b"],
      "vram_used_pct": 0.61,
      "queue_depth": 0,
      "inflight": 3,
      "effective_concurrent": 4,
      "per_token_ms": 37,
      "last_scraped": "2026-12-15T22:17:15Z"
    }
  ]
}
```

| Field | Meaning |
|---|---|
| `warm` | At least one model is loaded |
| `vram_used_pct` | 0 to 1. Ollama: GPU memory, needs `vram_total_mb`. vLLM: KV cache. 0 can mean unknown |
| `queue_depth` | Requests waiting inside the server (vLLM only) |
| `inflight` | Requests this replica is running there |
| `effective_concurrent` | Slots in force, set or estimated |
| `per_token_ms` | Measured speed. 0 = nothing measured yet |
