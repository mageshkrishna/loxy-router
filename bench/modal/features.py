"""GPU validation of LoxyRouter's v0.3 routing features on Modal.

One container, two L4 GPUs: two vLLM servers (one per GPU), LoxyRouter and
the load generator all run side by side, so there is no network hop between
router and engines and the whole run is one bill.

Phases (each records its own result or error):

  A. exact vs estimated prefix routing. vLLM publishes KV cache events over
     ZMQ; LoxyRouter in kv_events mode routes on them, vs the rendezvous
     hash. Small KV caches (--num-gpu-blocks-override) make the working set
     bigger than the fleet's cache. Runs alternate (hash, exact, hash, exact)
     with the prefix cache reset in between, so order doesn't favour a mode.
  B. LoRA affinity. Both servers serve two adapters with --max-loras 1 (one
     adapter per batch). Mixed traffic, affinity on vs off.
  C. Prefill/decode split. GPU0 prefill, GPU1 decode, KV moved by vLLM's
     NixlConnector, vs the same two GPUs serving whole requests. Long
     prompts, long answers: does decode stop stuttering when prefills land?

Usage (repo root):
    GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o bench/modal/loxy-router .
    modal run bench/modal/features.py              # all phases
    modal run bench/modal/features.py --phases A   # some

Cost guard: one function, hard timeout, no web endpoints, nothing left running.
"""

import json
import pathlib
import time

import modal

MODEL = "Qwen/Qwen2.5-1.5B-Instruct"
NAME = "qwen"
BLOCK = 16
TIMEOUT_S = 55 * 60

app = modal.App("loxy-features-bench")
hf_cache = modal.Volume.from_name("loxy-hf-cache", create_if_missing=True)
vllm_cache = modal.Volume.from_name("loxy-vllm-cache", create_if_missing=True)

here = pathlib.Path(__file__).parent
image = (
    modal.Image.debian_slim(python_version="3.12")
    .apt_install("curl")
    .uv_pip_install("vllm", "nixl", "peft", "huggingface_hub[hf_transfer]")
    .env({"HF_HUB_ENABLE_HF_TRANSFER": "1", "VLLM_SERVER_DEV_MODE": "1"})
    .add_local_file(here / "loxy-router", "/opt/loxy-router")
    .add_local_file(here.parent.parent / "test" / "local" / "workload.py", "/opt/workload.py")
)


# ── helpers (run inside the container) ──────────────────────────────────────

def sh(cmd, **kw):
    import subprocess
    return subprocess.run(cmd, shell=True, capture_output=True, text=True, **kw)


def wait_http(url, timeout=900):
    import urllib.request
    t = time.time()
    while time.time() - t < timeout:
        try:
            urllib.request.urlopen(url, timeout=2).read()
            return True
        except Exception:
            time.sleep(2)
    return False


class Fleet:
    """Two vLLM servers, one per GPU."""

    def __init__(self, extra=(), per_gpu=None, env=None, log="vllm"):
        import os, subprocess
        self.procs = []
        for gpu in (0, 1):
            port = 8000 + gpu
            args = [
                "vllm", "serve", MODEL, "--served-model-name", NAME,
                "--host", "127.0.0.1", "--port", str(port),
                "--max-model-len", "8192", "--block-size", str(BLOCK),
                "--enable-prefix-caching", "--gpu-memory-utilization", "0.85",
                *extra, *((per_gpu or {}).get(gpu, ())),
            ]
            e = dict(os.environ, CUDA_VISIBLE_DEVICES=str(gpu), **((env or {}).get(gpu, {})))
            f = open(f"/tmp/{log}{gpu}.log", "w")
            self.procs.append(subprocess.Popen(args, env=e, stdout=f, stderr=subprocess.STDOUT))
        self.log = log
        for gpu in (0, 1):
            if not wait_http(f"http://127.0.0.1:{8000 + gpu}/health"):
                tail = sh(f"grep -iE 'error|exception|nixl|ucx|not found|no module' /tmp/{log}{gpu}.log | grep -v '^ *File' | head -25").stdout
                self.stop()
                raise RuntimeError(f"vLLM on GPU{gpu} did not start:\n{tail}")

    def reset_cache(self):
        for gpu in (0, 1):
            sh(f"curl -s -X POST http://127.0.0.1:{8000 + gpu}/reset_prefix_cache")

    def metric(self, name):
        out = []
        for gpu in (0, 1):
            m = sh(f"curl -s http://127.0.0.1:{8000 + gpu}/metrics").stdout
            out.append(sum(float(l.split()[-1]) for l in m.splitlines() if l.startswith(name)))
        return out

    def stop(self):
        for p in self.procs:
            p.terminate()
        for p in self.procs:
            try:
                p.wait(60)
            except Exception:
                p.kill()
        time.sleep(5)


class Router:
    def __init__(self, cfg):
        import subprocess
        pathlib.Path("/tmp/loxy.yaml").write_text(cfg)
        self.f = open("/tmp/loxy.log", "a")
        self.p = subprocess.Popen(["/opt/loxy-router", "-config", "/tmp/loxy.yaml"], stdout=self.f, stderr=subprocess.STDOUT)
        if not wait_http("http://127.0.0.1:8080/health", 30):
            raise RuntimeError("router did not start: " + sh("tail -20 /tmp/loxy.log").stdout)
        time.sleep(3)  # first health + scrape, KV subscriptions

    def metrics(self, *prefixes):
        m = sh("curl -s http://127.0.0.1:8080/metrics").stdout
        return [l for l in m.splitlines() if l.startswith(prefixes)]

    def stop(self):
        self.p.terminate()
        self.p.wait(30)


def backends(extra="", models=NAME):
    return "".join(
        f"""  - name: gpu{g}
    url: http://127.0.0.1:{8000 + g}
    type: vllm
    models: [{models}]
    max_concurrent: 16
    kv_events_endpoint: tcp://127.0.0.1:{5557 + g}
{extra.format(g=g)}"""
        for g in (0, 1)
    )


def workload(*args):
    r = sh("python3 /opt/workload.py --url http://127.0.0.1:8080 " + " ".join(args))
    try:
        return json.loads(r.stdout.strip().splitlines()[-1])
    except Exception:
        return {"error": (r.stdout + r.stderr)[-800:]}


# ── phases ──────────────────────────────────────────────────────────────────

def phase_a():
    """Exact (KV events) vs estimated (hash) prefix routing under cache pressure."""
    kv = [
        ("--kv-events-config", json.dumps({"enable_kv_cache_events": True, "publisher": "zmq",
                                           "endpoint": f"tcp://*:{5557 + g}", "topic": "kv"}))
        for g in (0, 1)
    ]
    # 1024 blocks x 16 = ~16k tokens of KV per GPU; the workload's prefixes
    # total several times that.
    fleet = Fleet(extra=("--num-gpu-blocks-override", "1024"), per_gpu={0: kv[0], 1: kv[1]})
    tok = sh("""curl -s http://127.0.0.1:8000/tokenize -H 'Content-Type: application/json' -d '{"model":"qwen","prompt":"%s"}'"""
             % " ".join(["alpha", "beta", "gamma", "delta"] * 250)).stdout
    runs = []
    try:
        for mode in ("hash", "exact", "hash", "exact"):
            fleet.reset_cache()
            time.sleep(2)
            h0 = fleet.metric("vllm:prefix_cache_hits_total")
            q0 = fleet.metric("vllm:prefix_cache_queries_total")
            r = Router(f"""listen: 127.0.0.1:8080
polling: {{health_ms: 1000, scrape_ms: 500}}
kv_events: {{enabled: {str(mode == 'exact').lower()}}}
backends:
{backends()}""")
            res = workload("--model", NAME, "--prefixes", "16", "--prefix-words", "1800",
                           "--requests", "320", "--concurrency", "12", "--max-tokens", "16", "--seed", "5")
            h1 = fleet.metric("vllm:prefix_cache_hits_total")
            q1 = fleet.metric("vllm:prefix_cache_queries_total")
            res["mode"] = mode
            res["prefix_hit_rate"] = round((sum(h1) - sum(h0)) / max(1, sum(q1) - sum(q0)), 3)
            res["router"] = r.metrics("scheduler_route_decisions_total", "scheduler_kv_index_blocks")
            r.stop()
            runs.append(res)
    finally:
        fleet.stop()
    return {"tokenize_probe": tok[:200], "runs": runs}


def make_adapters():
    """Two random rank-16 LoRA adapters for the model (routing test only)."""
    import torch
    from peft import LoraConfig, get_peft_model
    from transformers import AutoModelForCausalLM
    for i, name in enumerate(("sql", "fin")):
        torch.manual_seed(i)
        base = AutoModelForCausalLM.from_pretrained(MODEL, torch_dtype=torch.float16)
        m = get_peft_model(base, LoraConfig(r=16, lora_alpha=16, target_modules=["q_proj", "k_proj", "v_proj", "o_proj"],
                                            init_lora_weights=False))
        m.save_pretrained(f"/tmp/lora/{name}")
        del m, base


def phase_b():
    """LoRA adapter affinity, max_loras=1 so a batch holds one adapter."""
    make_adapters()
    fleet = Fleet(extra=("--enable-lora", "--max-loras", "1", "--max-lora-rank", "16",
                         "--lora-modules", "sql=/tmp/lora/sql", "fin=/tmp/lora/fin"), log="lora")
    runs = []
    try:
        for mode in ("off", "on", "off", "on"):
            r = Router(f"""listen: 127.0.0.1:8080
polling: {{health_ms: 1000, scrape_ms: 250}}
prefix_routing: {{disabled: true}}
lora_routing: {{disabled: {str(mode == 'off').lower()}}}
backends:
{backends(models=NAME + ", sql, fin")}""")
            res = workload("--model", "sql,fin", "--prefixes", "400", "--prefix-words", "120",
                           "--requests", "400", "--concurrency", "24", "--max-tokens", "64", "--seed", "9")
            res["mode"] = mode
            res["router"] = r.metrics("scheduler_route_decisions_total")
            log = sh("grep '\"msg\":\"request\"' /tmp/loxy.log").stdout
            r.stop()
            sh("> /tmp/loxy.log")
            split = {}
            for line in log.splitlines():
                e = json.loads(line)
                k = f'{e["backend"]}/{e["model"].replace(":latest", "")}'
                split[k] = split.get(k, 0) + 1
            res["placement"] = split
            runs.append(res)
    finally:
        fleet.stop()
    return {"runs": runs}


def phase_c():
    """1 prefill + 1 decode GPU (NixlConnector) vs 2 GPUs serving whole requests."""
    nixl = ("--kv-transfer-config", json.dumps({"kv_connector": "NixlConnector", "kv_role": "kv_both"}))
    env = {g: {"VLLM_NIXL_SIDE_CHANNEL_PORT": str(5600 + g), "UCX_TLS": "all"} for g in (0, 1)}
    fleet = Fleet(extra=nixl, env=env, log="pd")
    runs = []
    try:
        for mode in ("aggregated", "disaggregated", "aggregated", "disaggregated"):
            fleet.reset_cache()
            role = "    role: ROLE{g}\n" if mode == "disaggregated" else ""
            cfg = backends(role).replace("ROLE0", "prefill").replace("ROLE1", "decode")
            r = Router(f"""listen: 127.0.0.1:8080
polling: {{health_ms: 1000, scrape_ms: 500}}
prefix_routing: {{disabled: true}}
backends:
{cfg}""")
            # Unique long prompts (no cache reuse), long answers.
            res = workload("--model", NAME, "--prefixes", "1000", "--zipf", "0", "--prefix-words", "2500",
                           "--requests", "160", "--concurrency", "8", "--max-tokens", "192", "--seed", "3")
            res["mode"] = mode
            res["router"] = r.metrics("scheduler_pd_requests_total", "scheduler_route_decisions_total")
            r.stop()
            runs.append(res)
    finally:
        tail = {g: sh(f"grep -i 'nixl\\|error' /tmp/pd{g}.log | tail -5").stdout for g in (0, 1)}
        fleet.stop()
    return {"runs": runs, "log_tail": tail}


@app.function(image=image, gpu="L4:2", cpu=8, memory=49152, timeout=TIMEOUT_S,
              volumes={"/root/.cache/huggingface": hf_cache, "/root/.cache/vllm": vllm_cache})
def run(phases: str = "ABC"):
    t0 = time.time()
    out = {"model": MODEL, "gpu": "2x L4", "vllm": sh("python3 -c 'import vllm; print(vllm.__version__)'").stdout.strip()}
    for p, fn in (("A", phase_a), ("B", phase_b), ("C", phase_c)):
        if p not in phases:
            continue
        s = time.time()
        try:
            out[p] = fn()
        except Exception as e:
            import traceback
            out[p] = {"error": traceback.format_exc()[-6000:]}
        out[p + "_seconds"] = round(time.time() - s)
        print(p, json.dumps(out[p])[:2000], flush=True)
    out["seconds"] = round(time.time() - t0)
    hf_cache.commit()
    vllm_cache.commit()
    return out


@app.local_entrypoint()
def main(phases: str = "ABC"):
    out = run.remote(phases)
    stamp = time.strftime("%Y%m%d-%H%M")
    path = here.parent / "results" / f"features-{stamp}.json"
    path.write_text(json.dumps(out, indent=2))
    print(json.dumps(out, indent=2))
    print("saved", path)
