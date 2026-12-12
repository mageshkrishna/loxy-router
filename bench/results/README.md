# Benchmark results

| File | Setup | Takeaway |
|---|---|---|
| `2026-12-12-cache-pressure.json` | 12 prompts × ~6k tokens, 49k-token KV cache per GPU | The headline result: −54% server TTFT, +31% throughput |
| `2026-12-12-cache-fits.json` | 16 prompts × ~2k tokens, 32k-token KV cache per GPU | Everything fits in every cache, so the gain is small (88% → 92% hit rate) |

Both: 2× NVIDIA L4 on Modal, vLLM 0.35, Qwen2.5-1.5B-Instruct, 320 requests, concurrency 8.
Produced by [`bench/modal/bench.py`](../modal/bench.py).
