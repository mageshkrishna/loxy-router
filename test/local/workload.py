#!/usr/bin/env python3
"""Cache-pressure workload for prefix routing (stdlib only).

N long shared prefixes (think: per-customer system prompts or documents)
with skewed popularity, each request = one prefix + a fresh question.
The fleet's KV caches together hold only some of the prefixes, so where a
request lands decides whether its prefix is recomputed.

Prints p50/p95 TTFT, throughput and errors as JSON on the last line.
"""
import argparse, json, random, statistics, threading, time, urllib.request

ap = argparse.ArgumentParser()
ap.add_argument("--url", default="http://127.0.0.1:8080")
ap.add_argument("--model", default="sim", help="model, or comma-separated models picked at random per request")
ap.add_argument("--prefixes", type=int, default=24)
ap.add_argument("--prefix-words", type=int, default=600)
ap.add_argument("--requests", type=int, default=300)
ap.add_argument("--concurrency", type=int, default=8)
ap.add_argument("--max-tokens", type=int, default=8)
ap.add_argument("--zipf", type=float, default=1.1)
ap.add_argument("--seed", type=int, default=7)
ap.add_argument("--tenant", default="")
ap.add_argument("--header", action="append", default=[])
args = ap.parse_args()

rng = random.Random(args.seed)
# Letter words: ~1-2 tokens each in BPE vocabularies (digit runs split per digit).
vocab = ["".join(rng.choice("abcdefghijklmnopqrstuvwxyz") for _ in range(rng.randint(3, 7))) for _ in range(5000)]
prefixes = [" ".join(rng.choice(vocab) for _ in range(args.prefix_words)) for _ in range(args.prefixes)]
weights = [1 / (i + 1) ** args.zipf for i in range(args.prefixes)]
plan = [(rng.choices(range(args.prefixes), weights)[0], i) for i in range(args.requests)]

models = args.model.split(",")
lock = threading.Lock()
ttfts, itls, errors, done = [], [], [], 0

def one(pi, i):
    body = {
        "model": models[i % len(models)] if len(models) > 1 else models[0],
        "messages": [
            {"role": "system", "content": prefixes[pi]},
            {"role": "user", "content": f"question {i}: summarize part {i % 7}"},
        ],
        "max_tokens": args.max_tokens,
        "stream": True,
    }
    req = urllib.request.Request(args.url + "/v1/chat/completions", data=json.dumps(body).encode(),
                                 headers={"Content-Type": "application/json"})
    if args.tenant:
        req.add_header("X-Tenant", args.tenant)
    for h in args.header:
        k, v = h.split(":", 1)
        req.add_header(k.strip(), v.strip())
    t0 = time.perf_counter()
    try:
        with urllib.request.urlopen(req, timeout=300) as r:
            first, last, gaps = None, None, []
            for line in r:
                if line.startswith(b"data:") and b"[DONE]" not in line:
                    now = time.perf_counter()
                    if first is None:
                        first = now - t0
                    elif last is not None:
                        gaps.append(now - last)
                    last = now
            with lock:
                ttfts.append(first if first is not None else time.perf_counter() - t0)
                itls.extend(gaps)
    except Exception as e:
        with lock:
            errors.append(str(e)[:120])

def worker(q):
    while True:
        with lock:
            if not q:
                return
            pi, i = q.pop()
        one(pi, i)

queue = list(reversed(plan))
start = time.perf_counter()
ts = [threading.Thread(target=worker, args=(queue,)) for _ in range(args.concurrency)]
[t.start() for t in ts]
[t.join() for t in ts]
wall = time.perf_counter() - start
q = statistics.quantiles(ttfts, n=100) if len(ttfts) > 1 else [0] * 99
qi = statistics.quantiles(itls, n=100) if len(itls) > 1 else [0] * 99
print(json.dumps({
    "requests": args.requests, "ok": len(ttfts), "errors": len(errors),
    "ttft_p50_ms": round(q[49] * 1000, 1), "ttft_p95_ms": round(q[94] * 1000, 1),
    "ttft_mean_ms": round(statistics.mean(ttfts) * 1000, 1) if ttfts else 0,
    "itl_p50_ms": round(qi[49] * 1000, 2), "itl_p95_ms": round(qi[94] * 1000, 2), "itl_p99_ms": round(qi[98] * 1000, 2),
    "rps": round(len(ttfts) / wall, 2), "wall_s": round(wall, 1), "first_errors": errors[:3],
}))
