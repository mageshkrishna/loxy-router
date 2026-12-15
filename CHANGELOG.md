# Changelog

## v0.3.0 (2026-12-15)

Kubernetes, several replicas, and proper handling of failing servers.

### Changed: check these when upgrading

- **Overload answers 429 with `Retry-After`.** It was 503. Update alerts and retry rules.
- **Requests wait at most 5 minutes in the queue** (`queue.max_wait_secs`).
- **Answers that are silent for 5 minutes are cut off** (`timeouts.stream_idle_secs`). Raise it if your servers queue for longer.
- **An answer that breaks off is reported as an error.** It used to look complete.
- `Cookie`, `Proxy-Authorization` and per-connection headers are no longer passed on.
- KV transfer fields from clients are removed.
- For vLLM, the 90% memory guard is a preference and no longer causes a 503.

### Added

- Kubernetes: endpoint picker for Gateway API inference gateways, pod discovery, Helm chart. [Guide](docs/kubernetes.md)
- Several replicas with shared state in Redis.
- Exact KV-cache routing, LoRA-aware routing, tenant fairness, prefill/decode split. [Details](docs/routing-features.md)
- Circuit breaker: a server that fails three times in a row rests for 15 s.
- `polling` settings, and the metric `scheduler_backend_tripped`.
- `GET /v1/models` and `GET /api/tags` list the models of all servers. They used to come from one server, or fail with 503 when every server had a `models:` list.
- CI on every pull request.

### Fixed

- A connection that the server had already closed no longer causes a 503.
- A server that refuses connections is marked down at once.
- Equally good servers take turns. The first in the list used to get everything.

## v0.2.0 (2026-12-12)

- Prompt-aware routing: requests with the same prompt start go to the same GPU. [Benchmark](docs/benchmarks.md)

## v0.1.1 and v0.1.0 (2026-06-10)

- First release: model-aware routing for Ollama and vLLM, memory guard, limits per server, priority queue, conversation pins, failover, Prometheus metrics.
