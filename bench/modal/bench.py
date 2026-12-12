"""Prefix-cache routing benchmark for LoxyRouter on Modal.

Two vLLM backends (one L4 GPU each) serve the same small model. A benchmark
container runs the LoxyRouter binary next to a load generator and replays the
same workload twice:

  1. prefix routing OFF  -> LoxyRouter's least-latency score only
  2. prefix routing ON   -> requests sharing a prompt prefix stick to one GPU

Workload: AGENTS distinct ~6k-token system prompts ("agents"), many users
asking short questions. Each backend's KV cache is capped (GPU_BLOCKS) so the
whole working set does not fit in one GPU's cache but does fit when split
across both: the regime where *which* GPU gets a request decides whether its
prefix is cached. We record client-side TTFT and vLLM's own prefix-cache
hit counters.

Usage (from the repo root):
    GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bench/modal/loxy-router .
    modal run bench/modal/bench.py

Cost guard: GPUs scale to zero 180s after the last request, every function
has a hard timeout, and max_containers=1 per backend.
"""

import json
import pathlib
import time

import modal

MODEL = "Qwen/Qwen2.5-1.5B-Instruct"
SERVED_NAME = "qwen"
GPU = "L4"
BLOCK_SIZE = 16
GPU_BLOCKS = 3072  # x16 tokens = ~49k tokens of KV cache per backend
AGENTS = 12
SYSTEM_WORDS = 5800  # ~6k tokens per system prompt (vocab words are ~1 token)
REQUESTS = 320
CONCURRENCY = 8
MAX_TOKENS = 24

app = modal.App("loxy-prefix-bench")

hf_cache = modal.Volume.from_name("loxy-hf-cache", create_if_missing=True)
vllm_cache = modal.Volume.from_name("loxy-vllm-cache", create_if_missing=True)

vllm_image = (
    modal.Image.debian_slim(python_version="3.12")
    .uv_pip_install("vllm", "huggingface_hub[hf_transfer]")
    .env({"HF_HUB_ENABLE_HF_TRANSFER": "1"})
)

here = pathlib.Path(__file__).parent
bench_image = (
    modal.Image.debian_slim(python_version="3.12")
    .uv_pip_install("httpx")
    .add_local_file(here / "loxy-router", "/opt/loxy-router")
)


def _start_vllm():
    import subprocess

    subprocess.Popen(
        [
            "vllm", "serve", MODEL,
            "--served-model-name", SERVED_NAME,
            "--host", "0.0.0.0", "--port", "8000",
            "--max-model-len", "8192",
            "--enable-prefix-caching",
            "--block-size", str(BLOCK_SIZE),
            "--num-gpu-blocks-override", str(GPU_BLOCKS),
            "--disable-log-requests",
        ]
    )


_backend = dict(
    image=vllm_image,
    gpu=GPU,
    volumes={"/root/.cache/huggingface": hf_cache, "/root/.cache/vllm": vllm_cache},
    max_containers=1,
    scaledown_window=180,
    timeout=30 * 60,
)


@app.function(**_backend)
@modal.concurrent(max_inputs=64)
@modal.web_server(port=8000, startup_timeout=15 * 60)
def backend_a():
    _start_vllm()


@app.function(**_backend)
@modal.concurrent(max_inputs=64)
@modal.web_server(port=8000, startup_timeout=15 * 60)
def backend_b():
    _start_vllm()


# ── benchmark side ────────────────────────────────────────────────────────────

def _system_prompt(agent: int, salt: str) -> str:
    import random

    rng = random.Random(f"{salt}-{agent}")
    vocab = ("policy account refund latency invoice shipment router cluster "
             "token cache gradient kernel tenant region quota alert billing "
             "upgrade replica schema backup migrate deploy rollback").split()
    body = " ".join(rng.choice(vocab) for _ in range(SYSTEM_WORDS))
    return f"[{salt}] You are support agent #{agent}. Follow this handbook strictly:\n{body}"


def _prefix_counters(urls):
    """Sums vLLM's prefix-cache counters and server-side TTFT histogram across backends."""
    import httpx

    hits = queries = ttft_sum = ttft_n = 0.0
    for u in urls:
        text = httpx.get(u + "/metrics", timeout=120).text
        for line in text.splitlines():
            if line.startswith("#"):
                continue
            name = line.split("{")[0].split(" ")[0]
            if name in ("vllm:prefix_cache_hits_total", "vllm:gpu_prefix_cache_hits_total"):
                hits += float(line.rsplit(" ", 1)[1])
            elif name in ("vllm:prefix_cache_queries_total", "vllm:gpu_prefix_cache_queries_total"):
                queries += float(line.rsplit(" ", 1)[1])
            elif name == "vllm:time_to_first_token_seconds_sum":
                ttft_sum += float(line.rsplit(" ", 1)[1])
            elif name == "vllm:time_to_first_token_seconds_count":
                ttft_n += float(line.rsplit(" ", 1)[1])
    return hits, queries, ttft_sum, ttft_n


def _run_workload(router: str, salt: str):
    import asyncio
    import random

    import httpx

    prompts = [_system_prompt(a, salt) for a in range(AGENTS)]
    rng = random.Random(7)  # identical request order for both runs
    jobs = [(rng.randrange(AGENTS), i) for i in range(REQUESTS)]

    async def one(client, agent, i):
        body = {
            "model": SERVED_NAME,
            "stream": True,
            "max_tokens": MAX_TOKENS,
            "temperature": 0,
            "messages": [
                {"role": "system", "content": prompts[agent]},
                {"role": "user", "content": f"Customer {i}: summarise rule {i % 97} in one line."},
            ],
        }
        t0 = time.perf_counter()
        ttft = None
        async with client.stream("POST", router + "/v1/chat/completions", json=body) as r:
            r.raise_for_status()
            async for line in r.aiter_lines():
                if ttft is None and line.startswith("data:") and '"content"' in line:
                    ttft = time.perf_counter() - t0
        return ttft if ttft is not None else time.perf_counter() - t0, time.perf_counter() - t0

    async def main():
        sem = asyncio.Semaphore(CONCURRENCY)
        async with httpx.AsyncClient(timeout=300, headers={"Content-Type": "application/json"}) as client:
            async def guarded(job):
                async with sem:
                    return await one(client, *job)
            t0 = time.perf_counter()
            res = await asyncio.gather(*(guarded(j) for j in jobs))
            return res, time.perf_counter() - t0

    return asyncio.run(main())


def _pct(xs, p):
    xs = sorted(xs)
    return xs[min(len(xs) - 1, int(p / 100 * len(xs)))]


@app.function(image=bench_image, timeout=40 * 60, cpu=2)
def bench(urls: list[str]) -> dict:
    import subprocess

    import httpx

    # Wake both GPUs together and keep polling until BOTH are up, so the one
    # that boots first is never idle long enough to scale down.
    import concurrent.futures as cf

    def healthy(u):
        try:
            return httpx.get(u + "/health", timeout=20).status_code == 200
        except Exception:
            return False

    with cf.ThreadPoolExecutor(len(urls)) as ex:
        for _ in range(120):
            if all(ex.map(healthy, urls)):
                break
            time.sleep(5)
        else:
            raise RuntimeError("backends never became healthy")

    results = {}
    for mode, disabled in (("prefix_off", True), ("prefix_on", False)):
        cfg = {
            "listen": ":8080",
            "prefix_routing": {"disabled": disabled},
            "backends": [
                {"name": f"gpu{i}", "url": u, "type": "vllm", "max_concurrent": 16}
                for i, u in enumerate(urls)
            ],
        }
        pathlib.Path("/tmp/loxy.yaml").write_text(json.dumps(cfg))  # JSON is valid YAML
        proc = subprocess.Popen(["/opt/loxy-router", "-config", "/tmp/loxy.yaml"])
        try:
            router = "http://127.0.0.1:8080"
            for _ in range(60):  # wait for the scraper to mark both backends warm
                try:
                    st = httpx.get(router + "/status", timeout=5).json()
                    if all(b["status"] == "up" and b["warm"] for b in st["backends"]):
                        break
                except Exception:
                    pass
                time.sleep(1)

            h0, q0, s0, n0 = _prefix_counters(urls)
            res, wall = _run_workload(router, salt=mode)
            h1, q1, s1, n1 = _prefix_counters(urls)
            routes = {
                line.split('"')[1]: int(float(line.rsplit(" ", 1)[1]))
                for line in httpx.get(router + "/metrics", timeout=10).text.splitlines()
                if line.startswith("scheduler_route_decisions_total")
            }
        finally:
            proc.terminate()
            proc.wait(timeout=30)

        ttfts = [r[0] * 1000 for r in res]
        results[mode] = {
            "requests": len(res),
            "ttft_ms_p50": round(_pct(ttfts, 50), 1),
            "ttft_ms_p90": round(_pct(ttfts, 90), 1),
            "ttft_ms_p99": round(_pct(ttfts, 99), 1),
            "ttft_ms_mean": round(sum(ttfts) / len(ttfts), 1),
            "wall_s": round(wall, 2),
            "req_per_s": round(len(res) / wall, 2),
            "server_ttft_ms_mean": round((s1 - s0) / (n1 - n0) * 1000, 1) if n1 > n0 else None,
            "prefix_cache_hit_rate": round((h1 - h0) / (q1 - q0), 4) if q1 > q0 else None,
            "route_decisions": routes,
        }
        print(mode, json.dumps(results[mode], indent=2))
        time.sleep(5)

    results["config"] = dict(model=MODEL, gpu=GPU, block_size=BLOCK_SIZE, gpu_blocks=GPU_BLOCKS, agents=AGENTS,
                             system_words=SYSTEM_WORDS, requests=REQUESTS,
                             concurrency=CONCURRENCY, max_tokens=MAX_TOKENS)
    return results


@app.local_entrypoint()
def main():
    urls = [backend_a.get_web_url(), backend_b.get_web_url()]
    print("backends:", urls)
    results = bench.remote(urls)
    out = here.parent / "results" / f"prefix-{time.strftime('%Y%m%d-%H%M%S')}.json"
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps(results, indent=2))
    print(json.dumps(results, indent=2))
    print("saved", out)
