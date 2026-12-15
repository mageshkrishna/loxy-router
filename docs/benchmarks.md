# Benchmarks

Everything here was measured on rented GPUs with real Ollama and vLLM, unless it says *simulator*. Raw numbers are in
[`bench/results/`](../bench/results/).

| Test | Result | How sure |
|---|---|---|
| [Prompt-aware routing](#prefix-routing-2-nvidia-l4) | First token 54% faster on the server, 31% more requests/s | One run per setting |
| [Model-aware routing](#model-warmth-nvidia-a40-single-and-4-gpu) | 70 s cold, about 1 s loaded | Measured on one model and GPU type |
| [Exact KV-cache routing](#exact-kv-cache-routing-vs-hash-prefix-routing) | **No gain** over the hash | Two runs, only 2 GPUs |
| [LoRA routing](#lora-adapter-affinity) | Median 4–5× faster, **slowest 5% slower** | Two runs |
| [Prefill/decode](#prefilldecode-split) | **Not measured** | Simulator only |

**Words used.** *TTFT*: time to first token. *p50*: half of the requests were faster than this. *p95*: 95% were faster, so it shows the slow ones.

**Not measured:** other routers under the same load, more than 4 GPUs, and the failure handling added after these runs.

## Prefix routing: 2× NVIDIA L4

<p align="center"><img src="prefix-benchmark.svg" alt="Prefix routing benchmark chart" width="900"></p>

**Setup:** 2× L4 on [Modal](https://modal.com), vLLM 0.35, Qwen2.5-1.5B-Instruct, prefix caching on.
Each GPU's KV cache is capped at 49k tokens. 12 "agents", each with its own ~6k-token system prompt, answer
320 short questions in random order, 8 at a time. Both runs replay the exact same request sequence.

All 12 prompts together (~70k tokens) don't fit in one GPU's cache, but half of them do. That's the situation
prefix routing is for: *which* GPU gets a request decides whether its prompt is already cached.

| | Off | **On** | Change |
|---|---|---|---|
| Prompt cache hit rate (vLLM) | 70.8% | **91.2%** | +20 pts |
| Time to first token, server-side mean (vLLM) | 285 ms | **131 ms** | **−54%** |
| Time to first token, client p50 | 676 ms | **465 ms** | −31% |
| Time to first token, client p90 | 1088 ms | **861 ms** | −21% |
| Throughput | 6.6 req/s | **8.7 req/s** | **+31%** |
| Requests placed by prefix | 0 | 305 / 320 | 15 moved to a less busy GPU |

**Honest notes**

- One run per setting. Treat it as a strong signal, not a precise number.
- Client times include the network hop to Modal; the server-side numbers come from vLLM's own metrics.
- When every prompt fits in every GPU's cache, the gain is small: we measured 88% → 92% hit rate in that setup.
  Prefix routing pays off when cache space is the bottleneck (long prompts, many agents, big models).

**Reproduce** (about $0.12 of GPU time):

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bench/modal/loxy-router .
modal run bench/modal/bench.py
```

## Model warmth: NVIDIA A40 (single and 4-GPU)

Real Ollama and vLLM 0.11.0 backends.

| What | Result |
|---|---|
| Warm routing vs cold load | **37 s** cold → **~0.7 s** warm, same request |
| 32B model on 4×A40 | qwen3:32b cold **70 s**, reload **~8 s**, warm **~1.0 s** |
| Failover | Backend killed mid-test → rerouted to the other warm backend in **2.9 s**, no reload |
| Proxy overhead | **+8 ms** p50 vs calling the backend directly |
| Under load | 0 errors across ~450 concurrent requests |
| Memory | 10 MB idle → 125 MB at 100 concurrent 512 KB requests, no leak |

Testing on real hardware found two routing bugs that small models can't expose:
[Two routing bugs I could only find by renting 4×A40s](https://mageshkrishna.github.io/2026/06/12/two-routing-bugs-4xa40.html).

## v0.3 routing features (2× L4)

These features are [unreleased](README.md#versions).

`bench/modal/features.py`: one Modal container with two L4 GPUs, vLLM 0.35.0,
Qwen2.5-1.5B-Instruct, with LoxyRouter and the load generator on the same
host. Each comparison ran twice in alternating order. Raw data:
`bench/results/features-20261214-2348.json`.

### Exact KV-cache routing vs hash prefix routing

Each GPU's KV cache was capped at 1,024 blocks (16k tokens). 16 shared
prefixes of about 3k tokens, Zipf popularity, 320 requests, 12 concurrent.

| Mode | TTFT p50 | TTFT p95 | Prefix hit rate | req/s |
|---|---|---|---|---|
| hash | 1007 / 1070 ms | 2416 / 2710 ms | 40.5% / 39.4% | 6.9 / 6.6 |
| exact (KV events) | 1097 / 1074 ms | 2318 / 3048 ms | 41.2% / 39.4% | 6.9 / 6.5 |

**No measurable win on this workload.** The event pipeline works on real
vLLM: the index tracked 1,019–1,021 blocks per GPU against a 1,024-block
cache, and 120–139 requests per run were placed by exact match. With two
GPUs, though, the hash already sends almost every prefix to the right place.
Exact routing should pay off with more GPUs, uneven load, or the prefill pod
of a P/D split. That still needs measuring.

### LoRA adapter affinity

Two rank-16 adapters on both GPUs with `--max-loras 1`. 400 requests
alternating between the adapters, 24 concurrent.

| Affinity | TTFT p50 | TTFT p95 | TTFT mean | req/s |
|---|---|---|---|---|
| off | 1054 / 1068 ms | 1403 / 1332 ms | 762 / 686 ms | 13.4 / 13.8 |
| on | **227 / 275 ms** | 3182 / 2203 ms | 792 / 726 ms | 12.9 / 13.6 |

**The median request gets its first token 4–5× sooner, but the tail is worse
and throughput is the same.** The adapters did not fully separate:
`gpu0/sql 106, gpu0/fin 88` in one run. Once both GPUs hold both adapters in
flight, the filter can't tell them apart. On the simulator the adapters
separated 100%. Real vLLM keeps requests in flight longer, so the two adapters
mix during the opening burst. Next step: make the load bound stop overriding
the adapter preference during the opening burst.

### Prefill/decode split

**Not measured.** vLLM's NixlConnector could not start inside Modal's
container sandbox: UCX found no network interface
(`scandir(/sys/class/net) failed`, `no active messages transport`). The
two-phase protocol is verified against llm-d-inference-sim
(`test/local/features.sh`, 20/20 requests disaggregated), but there are no
GPU latency numbers for it yet. It needs a host where UCX can see the network,
such as a normal VM or Kubernetes node.
