# LoxyRouter roadmap

Priorities derived from real community problems (r/LocalLLaMA, r/LLMDevs, GitHub issues).
Each item links back to the gap it closes. Items are ordered by impact vs. effort.

---

## Ship next (v0.2)

### Generic OpenAI-compatible backend type

**Community signal:** Many users run llama.cpp, LM Studio, or Koboldcpp — all speak `/v1/chat/completions` but are neither Ollama nor vLLM. Right now they can't use LoxyRouter at all.

**What it closes:** Expands the addressable fleet from "Ollama or vLLM only" to "any OpenAI-compatible server."

**What it takes:** A third backend type (`type: openai`) that uses `/v1/models` for model discovery and falls back to load-only routing when no VRAM signal exists. No warmth polling — just queue-depth routing.

---

### Circuit breakers per backend

**Community signal:** "When one key hits rate limits, naive rotation keeps hammering it. Other keys get overwhelmed." / "We track success rates, response times, and error patterns per provider... If error rate spikes above threshold, that provider goes into circuit breaker state."

**What it closes:** Right now LoxyRouter retries on failure but has no memory of a backend that's been failing repeatedly. A backend that is OOMing or network-partitioned keeps getting traffic until the scraper marks it DOWN.

**What it takes:** A simple state machine per backend: CLOSED (normal) → OPEN (failing, stop routing) → HALF-OPEN (probe with one request) → CLOSED. Trigger on N consecutive errors within a window. Already have the error tracking plumbing; need the state machine.

---

### KV cache saturation threshold

**Community signal:** "Monitor nvidia-smi via a sidecar, and trigger drain+failover when utilization crosses 90% for >3 consecutive seconds." / "you might want to use something domain specific like the KV cache utilization metric."

**What it closes:** LoxyRouter already reads `kv_cache_usage_perc` from vLLM. It doesn't yet use it to stop routing new requests to a saturated backend. A backend at 95% KV cache will OOM on the next large-context request.

**What it takes:** A configurable threshold (e.g. `kv_cache_max_pct: 0.90` in config). When exceeded, treat the backend as full — score it as cold even if the model is warm. Already have the metric; need the gate.

---

## Ship after (v0.3)

### Weighted backends

**Community signal:** "weighted load balancing with real-time health tracking" / "The remote GPU above gets roughly 3× the requests."

**What it closes:** Heterogeneous fleets — e.g. one A100 and two 3090s. Right now the A100 gets the same routing weight as a 3090 once all models are warm. A weight multiplier lets operators express "this backend is 3× faster."

**What it takes:** An optional `weight: N` in backend config. Multiply the backend's score by `1/weight` so higher-weight backends win ties. Warmth still dominates; weight is a tiebreaker for equal-warmth scenarios.

---

### Passive failover with health state

**Community signal:** "health checks ping each endpoint in the background, and network errors during requests also trigger immediate passive failover."

**What it closes:** LoxyRouter currently fails a request and returns an error if the chosen backend is unreachable. It doesn't automatically retry on a different backend.

**What it takes:** On a connection error or 5xx from the backend, mark it degraded for N seconds and retry the request on the next-best backend. This is the "2.9 s warm failover" we measured — make it automatic instead of requiring the client to retry.

---

### Dynamic backend registration via config reload

**Community signal:** Kubernetes autoscaling users need new pods to join the routing pool without a restart.

**What it closes:** Currently requires a restart to add or remove backends.

**Status:** On Kubernetes this is done: `discovery:` re-resolves a headless Service and pods join or leave the pool without a restart (see [kubernetes.md](kubernetes.md)). Still open outside Kubernetes: watch the config file and hot-reload `backends:` with the same `BackendPool.Sync`.

---

## Deliberately out of scope

These keep coming up in community discussions. LoxyRouter will not build them — not because they're unimportant, but because other tools already do them well and building them would dilute focus.

| Feature | Why out of scope | Use instead |
|---|---|---|
| API key rotation / rate-limit management | Cloud provider problem, not GPU fleet problem | LiteLLM, Bifrost |
| Semantic routing (route by request content) | Content inspection is a gateway feature, not a placement feature | OpenZiti llm-gateway |
| Request hedging (parallel speculative requests) | Doubles backend load; wrong layer for this optimization | Application-level |
| Prefix caching / request coalescing | Inference engine's job (vLLM already does this) | vLLM built-in |
| Spawning / supervising backend processes | Process manager's job | llama-swap, systemd |
| Cloud provider fallback | LiteLLM composes with LoxyRouter for this | LiteLLM → LoxyRouter |
| Zero-trust overlay networking | Network layer, not routing layer | OpenZiti, Tailscale |

---

## What the community is missing that LoxyRouter already does

Worth knowing when you post or comment — these are differentiators most threads don't mention:

- **Warmth-aware routing** — no other open-source proxy polls `/api/ps` or `/metrics` and uses it to avoid cold loads. The community keeps recommending nginx + least_conn, which causes constant reloads.
- **VRAM-aware cold placement** — when nothing is warm, route to the backend with the most free VRAM, not a random one. Prevents cascading evictions on multi-model fleets.
- **Measured cold-load cost** — we have real numbers: 70 s truly cold, 8 s page cache, 1 s warm (qwen3:32b, NVIDIA A40). Most community advice is qualitative.
- **EWMA per-token latency** — routing signal is measured decode speed, not request count. A backend that's warm but slow (thermal throttle, memory pressure) scores lower automatically.
