# Benchmarks

Everything here was measured on rented GPUs with real Ollama and vLLM. Raw numbers for the prefix benchmark are in
[`bench/results/`](../bench/results/).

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
