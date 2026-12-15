# Configuration

Settings come from a YAML file: `loxy-router -config config.yaml`. Without a file, LoxyRouter looks for servers itself.
Changes need a restart.

## Start without a file

| You do | LoxyRouter does |
|---|---|
| Nothing | Looks for Ollama on `localhost:11434` to `11437` |
| `SCHEDULER_BACKENDS=http://a:11434,http://b:11434` | Uses these, as Ollama servers |

If it finds nothing, it exits with an error. For vLLM, use a file.

## A typical file

```yaml
listen: ":8080"

backends:
  - name: gpu-1
    url: "http://10.0.0.1:11434"
    type: ollama
    vram_total_mb: 24576      # turns on the memory guard
    max_concurrent: 4

  - name: gpu-2
    url: "http://10.0.0.2:8000"
    type: vllm
    models: [qwen3-32b]       # always list the model of a vLLM server
    max_concurrent: 32

api_keys: ["sk-your-secret"]      # clients must send this
backend_api_key: "server-secret"  # LoxyRouter sends this to the servers
```

A longer file with comments: [`config.yaml`](../config.yaml).

## All settings

† = [unreleased](README.md#versions).

### Top level

| Setting | Default | Meaning |
|---|---|---|
| `listen` | `:8080` | Address and port |
| `api_keys` | none | Keys that clients may use. Empty = open to everyone |
| `backend_api_key` | none | Key sent to the servers. [Set it if you set `api_keys`](security.md#two-kinds-of-keys) |

### `backends`

| Setting | Default | Meaning |
|---|---|---|
| `name` | required | Any unique name. Used in logs and metrics. Prompt routing depends on it, so renaming a server moves its prompts |
| `url` | required | Base address, without `/v1` |
| `type` | `ollama` | `ollama` or `vllm` |
| `models` | any model | Models this server has. **Always set it for vLLM**, and see [the side effect on model lists](limits.md#model-lists-come-from-one-server) |
| `max_concurrent` | estimated | Most requests at once. [How it is estimated](how-it-works.md#6-claim-a-slot) |
| `vram_total_mb` | unknown | Ollama only. Needed for the memory guard and a good `max_concurrent` estimate |
| `api_key` | `backend_api_key` | Key for this server |
| `role` † | both | `prefill` or `decode`. [Details](routing-features.md#prefilldecode-disaggregation) |
| `kv_events_endpoint` † | server's host + `kv_events.port` | Where this vLLM publishes cache events |

**Choosing `max_concurrent`.** Too low wastes GPU time, and too high makes everyone slow. Starting points: Ollama on a GPU
4–8 (set `OLLAMA_NUM_PARALLEL` to the same number), vLLM on an A100 30–50, CPU 1–2.

### `prefix_routing`

| Setting | Default | Meaning |
|---|---|---|
| `disabled` | `false` | Turn off prompt-aware routing |
| `bytes` | `1024` | How much of the prompt start is compared |
| `max_load_skew` | `4` | Give up the cache hit if that server has this many more requests than the least busy one. LoRA and exact KV routing use it too |

**Tuning `bytes`.** It should cover what your requests share and little more. If many different apps start with the same
1 KB, raise it so that they spread out. If your shared prompt is shorter than 1 KB, lower it, because otherwise each user's own text becomes part of the comparison.

### `queue`

| Setting | Default | Meaning |
|---|---|---|
| `interactive` | `50` | How many requests of this priority may wait |
| `batch` | `200` | |
| `background` | `100` | |
| `max_wait_secs` † | `300` | Longest wait, then 429. Negative = no limit |

For the three sizes, 0 means the default and a negative number means no limit. Requests only wait when [all servers are full](limits.md#queueing-looks-at-all-servers-together).

### `timeouts`

| Setting | Default | Meaning |
|---|---|---|
| `response_header_secs` | `120` | Longest wait until a server starts to answer. Must be longer than loading a model |
| `stream_idle_secs` † | `300` | Longest silence inside an answer, including the wait for the first token. Negative = no limit |
| `shutdown_secs` | `30` | How long running requests may finish at shutdown |

[What these protect against](failure-handling.md#timeouts).

### `polling` †

| Setting | Default | Meaning |
|---|---|---|
| `health_ms` | `5000` | Time between health checks |
| `scrape_ms` | `2000` | Time between reads of models, memory and queue |

Every replica checks every server. With many of both, use larger values.

### `tenants` †

| Setting | Default | Meaning |
|---|---|---|
| `header` | `X-Tenant` | Header that names the tenant |
| `weights` | all 1 | `{search: 3, batch-eval: 1}`: search gets three times the share |
| `default_weight` | `1` | Weight of tenants that aren't listed |
| `max_inflight` | none | `{batch-eval: 8}`: most running requests of a tenant, per replica |

[How sharing works](routing-features.md#tenant-fairness).

### `lora_routing` †

| Setting | Default | Meaning |
|---|---|---|
| `disabled` | `false` | Turn off LoRA-aware routing |

### `kv_events` †

| Setting | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Follow vLLM's cache events |
| `port` | `5557` | Port where vLLM publishes |
| `topic` | all | Only follow this ZMQ topic |
| `tokenize_timeout_ms` | `500` | If tokenizing takes longer, the hash decides |

### `endpoint_picker` †

| Setting | Default | Meaning |
|---|---|---|
| `enabled` | `false` | Answer a Kubernetes gateway over gRPC. The HTTP proxy keeps running |
| `grpc_port` | `9002` | |
| `health_port` | `9003` | gRPC health checks, services `liveness` and `readiness` |
| `tls` | `true` | Self-signed certificate, which gateways expect |
| `fallbacks` | `0` | Also name this many next-best pods. Keep 0 for agentgateway v1.8.1, which rejects lists |

### `discovery` †

| Setting | Default | Meaning |
|---|---|---|
| `service` | none | Service whose pods become servers. Empty = off |
| `mode` | `dns` | `dns` or `kubernetes`. [Difference](kubernetes.md#finding-pods) |
| `port`, `ports` | required | Model server port or ports on each pod |
| `type` | `vllm` | Note that `backends` default to `ollama` |
| `models`, `vram_total_mb`, `max_concurrent` | | As in `backends`, for every pod found |
| `interval_secs` | `10` | Time between lookups in `dns` mode |

### `state` †

| Setting | Default | Meaning |
|---|---|---|
| `backend` | `memory` | `memory` for one replica, `redis` for several |
| `redis.addr` | | `host:port` |
| `redis.username`, `redis.password`, `redis.db`, `redis.tls` | | Connection. Prefer `LOXY_REDIS_PASSWORD` for the password |
| `redis.key_prefix` | `loxy` | Use a different one for each LoxyRouter group that shares a Redis |
| `sync_interval_ms` | `250` | How often the counts of other replicas are read |
| `startup_wait_secs` | `30` | How long to wait for Redis at start |
| `replica_id` | host name | Must be different for each replica |

## Flags and environment variables

A flag wins over an environment variable, which wins over the file.

| Flag | Variable | Same as |
|---|---|---|
| `-config` | | Path of the file |
| `-state` † | `LOXY_STATE_BACKEND` | `state.backend` |
| `-redis-addr` † | `LOXY_REDIS_ADDR` | `state.redis.addr` |
| | `LOXY_REDIS_USERNAME`, `_PASSWORD`, `_DB`, `_TLS`, `_KEY_PREFIX` † | `state.redis.*` |
| | `LOXY_REPLICA_ID` † | `state.replica_id` |
| | `LOXY_EPP_ENABLED` † | `endpoint_picker.enabled` |
| | `LOXY_DISCOVERY_SERVICE` † | `discovery.service` |
| | `SCHEDULER_BACKENDS` | Server list. **Only used without `-config`** |

## Before production

- [ ] `api_keys` **and** `backend_api_key` are set ([why both](security.md#two-kinds-of-keys))
- [ ] TLS is handled in front of LoxyRouter
- [ ] Every vLLM server has a `models:` list
- [ ] `max_concurrent` is set for every server
- [ ] Ollama servers have `vram_total_mb`
- [ ] `response_header_secs` is longer than your slowest model load
- [ ] Prometheus reads `/metrics`, with [alerts](monitoring.md#suggested-alerts)
- [ ] You have read the [limits](limits.md)

**A misspelled setting is ignored without a warning.** After starting, check `/status` to see that your servers and limits arrived.
