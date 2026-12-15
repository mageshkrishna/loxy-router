# Monitoring

| | Use it for |
|---|---|
| `GET /metrics` | Dashboards and alerts (Prometheus) |
| `GET /status` | A quick look by hand. [Fields](api.md#get-status) |
| Logs on stderr | One JSON line per request |

## Metrics

Names start with `scheduler_`. Rows marked † are [unreleased](README.md#versions).

**Servers** (label `backend`)

| Metric | Meaning |
|---|---|
| `scheduler_backend_up` | 1 if the server is reachable |
| `scheduler_backend_tripped` † | 1 while it rests after repeated failures |
| `scheduler_backend_inflight` | Requests this replica is running there |
| `scheduler_backend_inflight_remote` † | Requests other replicas are running there |
| `scheduler_backend_model_warm` | 1 if a model is loaded |
| `scheduler_backend_vram_used_pct` | Memory in use, 0 to 1. vLLM: KV cache. 0 can mean unknown |
| `scheduler_backend_queue_depth` | Requests waiting inside the server (vLLM) |
| `scheduler_backend_per_token_ms` | Measured time per token |
| `scheduler_kv_index_blocks` † | Cache blocks known from KV events (only if turned on) |

**Queue**

| Metric | Meaning |
|---|---|
| `scheduler_gate_inflight` | Requests running |
| `scheduler_gate_max_inflight` | Slots of all servers together. 0 = no limit |
| `scheduler_gate_queued{priority}` | Requests waiting |

**Requests** (counters)

| Metric | Meaning |
|---|---|
| `scheduler_requests_total{backend,status}` | Answers by server and status code. Doesn't include 429 and 503 from LoxyRouter itself |
| `scheduler_route_decisions_total{reason}` | Which rule chose the server |
| `scheduler_pd_requests_total{outcome}` † | Prefill/decode: `disaggregated` or `prefill_failed` |

### Reading the routing reasons

| `reason` | The server was chosen because |
|---|---|
| `affinity` | It has this conversation |
| `prefix` | Its turn by prompt hash |
| `kvcache` † | Its cache events show it holds the prompt |
| `lora` † | It has the adapter loaded |
| `score` | It has the shortest expected wait |
| `plugin` | Your plugin said so |
| `fallback` † | The gateway's first choice failed |
| `prefill_*` † | Same reasons, for the prefill step |

Mostly `prefix` or `affinity` means caches are being reused. Mostly `score` means prompts are too different, or servers are too unevenly loaded for cache hits.

## Useful queries

```promql
# Share of requests placed by cache
sum(rate(scheduler_route_decisions_total{reason=~"prefix|kvcache|affinity"}[5m]))
  / sum(rate(scheduler_route_decisions_total[5m]))

# Server errors by backend
sum by (backend) (rate(scheduler_requests_total{status=~"5.."}[5m]))

# How full is the fleet
scheduler_gate_inflight / (scheduler_gate_max_inflight > 0)
```

## Suggested alerts

```yaml
groups:
  - name: loxy-router
    rules:
      - alert: LLMBackendDown
        expr: scheduler_backend_up == 0
        for: 2m
      - alert: LLMBackendFailing       # up, but requests to it fail
        expr: max_over_time(scheduler_backend_tripped[5m]) == 1
        for: 5m
      - alert: LLMRequestsQueueing
        expr: scheduler_gate_queued{priority="interactive"} > 0
        for: 5m
```

The times are starting points. Adjust them to your traffic.

## Logs

```json
{"time":"2026-12-15T22:17:13Z","level":"INFO","msg":"request","method":"POST","path":"/v1/chat/completions","model":"llama:latest","backend":"gpu-1","priority":"interactive","conversation_id":"","status":200,"retries":0,"latency_ms":812,"tokens":96,"per_token_ms":8,"client_gone":false}
```

`tokens` is exact when the server reports it, otherwise an estimate. Prompts are never logged, but **conversation IDs are**, so don't put personal data in them.

| Message | Meaning |
|---|---|
| `backend down` / `backend up` | Health changed |
| `backend failed before responding, retrying` | Trying another server |
| `backend failed mid-response, dropping client connection` | A client got a cut-off answer |
| `admission rejected` | A client got a 429. `err` says whether the queue was full or the wait too long |
| `no backend` | A client got a 503 |
| `scrape failed` | Server state couldn't be read |
| `redis reserve failed, using local count` | Redis is unreachable |
| `epp request` | One decision in gateway mode |

## Prometheus setup

```yaml
scrape_configs:
  - job_name: loxy-router
    static_configs:
      - targets: ["loxy-host:8080"]
```

With several replicas, scrape each one. On Kubernetes with the Prometheus Operator, set `serviceMonitor.enabled=true` in the chart.
