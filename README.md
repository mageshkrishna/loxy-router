<div align="center">

# LoxyRouter

**A smart router for your own LLM servers.**<br>
Put it in front of several Ollama or vLLM machines. It sends every request to the GPU that can answer fastest.

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![Single binary](https://img.shields.io/badge/deploy-single%20binary-success)](#quickstart)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

</div>

<p align="center"><img src="docs/architecture.svg" alt="LoxyRouter architecture: your app sends requests to LoxyRouter, which runs intake, an admission gate, a scheduler and a proxy, reads live GPU state, and forwards each request to the best of your Ollama or vLLM GPU servers" width="900"></p>

Your app changes one URL. LoxyRouter decides which GPU gets each request.

---

## Why not just round-robin?

Because GPUs remember things, and a plain load balancer ignores that.

### 1. Which GPU already has the model loaded

Loading a model into GPU memory takes **25–120 seconds**. A round-robin balancer keeps sending requests to GPUs
that don't have the model, so they keep loading and unloading. LoxyRouter sends each request to a GPU where the
model is already loaded.

<p align="center"><img src="docs/comparison.svg" alt="Round-robin causes constant model reloads; LoxyRouter keeps each model warm" width="820"></p>

### 2. Which GPU already read this prompt

LLM servers cache prompts they've recently processed. If the same system prompt comes back, the server skips
re-reading it. But each GPU has its own cache, so LoxyRouter sends prompts that start the same way to the same GPU.

<p align="center"><img src="docs/prefix-routing.svg" alt="Without prefix routing every GPU caches every prompt and overflows; with it each prompt lives on one GPU" width="820"></p>

---

## Results

<p align="center"><img src="docs/prefix-benchmark.svg" alt="Prefix routing: 54% faster first token, 31% more requests per second, 91% vs 71% cache hit rate" width="820"></p>

| Feature | Measured on | Result |
|---|---|---|
| Prompt-aware routing | 2× L4, vLLM | **54% faster** first token, **31% more** requests/s |
| Model-aware routing | 4× A40, Ollama | **70 s** cold load → **~1 s** warm hit |
| Failover | A40 | dead backend → other warm GPU in **2.9 s** |
| Router overhead | A40 | **+8 ms** |

Full setup, honest caveats and how to reproduce: **[docs/benchmarks.md](docs/benchmarks.md)**

---

## Quickstart

**1. Install**

```bash
go install github.com/mageshkrishna/loxy-router@latest
```

**2. Run**

```bash
loxy-router                     # finds Ollama on localhost automatically
loxy-router -config config.yaml # or list your servers in a file
```

**3. Point your app at it**

```bash
curl localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"llama3.2:1b","messages":[{"role":"user","content":"hi"}]}'
```

Works with any OpenAI or Ollama client. Check it's healthy with `curl localhost:8080/status`.

Minimal `config.yaml`:

```yaml
backends:
  - name: gpu-1
    url: "http://10.0.0.1:11434"
    type: ollama
  - name: gpu-2
    url: "http://10.0.0.2:8000"
    type: vllm
```

### Or let your coding agent set it up

Paste this into Claude Code, Cursor, Codex or any coding agent:

```text
Set up LoxyRouter (https://github.com/mageshkrishna/loxy-router) in front of my LLM servers.

1. Install it: `go install github.com/mageshkrishna/loxy-router@latest`
   (if Go isn't installed, download the binary from the GitHub Releases page).
2. Find my LLM servers: check for Ollama on localhost ports 11434-11437 (GET /api/tags)
   and vLLM on port 8000 (GET /v1/models). Ask me for any remote server addresses.
3. Write a config.yaml listing every server found, with `type: ollama` or `type: vllm`.
   Use the format in docs/configuration.md of that repo.
4. Start it: `loxy-router -config config.yaml` (listens on :8080).
5. Verify: GET http://localhost:8080/status must show every backend as "up",
   then send one test chat request to http://localhost:8080/v1/chat/completions.
6. Find where my app sets its LLM base URL and change it to http://localhost:8080
   (keep the /v1 path if the app uses one). Show me the diff before saving.
7. If LoxyRouter will be reachable from other machines, add `api_keys` to the config.

Tell me what you found and changed at each step.
```

---

## All features

**Routing: which GPU gets the request**

| Feature | What it means |
|---|---|
| **Model-aware routing** | Sends the request to a GPU that already has the model loaded, so you skip the 25–120 s load. |
| **Prompt-aware routing** (new) | Requests that start with the same prompt go to the GPU that already cached it, so the first token arrives sooner. |
| **Conversation pinning** | Send `X-Conversation-Id` and every turn of a chat goes to the same GPU. |
| **Learns real speed** | Measures how fast each GPU generates tokens and prefers faster ones. One slow cold load doesn't count against a GPU. |
| **Smart spillover** | If the GPU with the model is overloaded, it's cheaper to load the model on an idle GPU, so LoxyRouter does that. |

**Safety: keeping GPUs alive**

| Feature | What it means |
|---|---|
| **Memory guard** | Stops sending work to a GPU above 90% memory (or 90% KV cache on vLLM) before it crashes. |
| **Hard limits per GPU** | `max_concurrent` is a real ceiling, even when many requests arrive at once. |
| **Priority queues** | When every GPU is full, `interactive` requests go before `batch` and `background`. Past the queue limit, a fast 429 with `Retry-After`. |
| **Automatic failover** | If a GPU is unreachable or hangs, the request retries on the next best one, and a GPU that keeps failing is rested. |
| **No silent half answers** | If a GPU dies mid-answer, the client gets an error instead of a reply that looks finished. |
| **Graceful shutdown** | On restart it finishes streaming answers already in progress before exiting. |

**Operations: easy to run**

| Feature | What it means |
|---|---|
| **Drop-in** | Speaks the OpenAI (`/v1`) and Ollama (`/api`) APIs and never rewrites your request. |
| **Zero config to start** | Finds Ollama on localhost by itself. |
| **Monitoring** | Prometheus `/metrics`, a live `/status` page, and a count of why each request went where it did. |
| **Auth both ways** | API keys for your clients, and a separate key for your GPU servers. Client keys never leak through. |
| **Custom routing** | Override placement for any model with a one-method Go plugin (`SchedulerPlugin`). |
| **Exact KV-cache routing** (new, experimental) | Follows vLLM's own cache events to send a prompt to the GPU that really holds it. [Details](docs/routing-features.md) |
| **LoRA-aware routing** (new) | Keeps each LoRA adapter on GPUs that already have it loaded. |
| **Tenant fairness** (new) | `X-Tenant` header + weights: one team's batch job can't starve everyone else. |
| **Prefill/decode split** (new, experimental) | Runs the prompt on one vLLM server and generation on another (NIXL). |
| **Kubernetes gateway mode** (new) | Plugs into Envoy Gateway, kgateway, agentgateway or Istio as the Gateway API Inference Extension's *endpoint picker*, finds vLLM pods by itself, and scales to many replicas with Redis. Helm chart included. [Guide](docs/kubernetes.md) |
| **One binary** | No database and no sidecar. Runs on a laptop, a GPU box or Kubernetes. Also ships as a Docker image. |

Running several GPUs in one box with Ollama? See [`examples/multi-gpu-ollama`](examples/multi-gpu-ollama).

---

## Learn more

| | |
|---|---|
| [How it works](docs/how-it-works.md) | How a backend is chosen, step by step |
| [Configuration](docs/configuration.md) | All options, headers, endpoints, production tips |
| [Kubernetes](docs/kubernetes.md) | Run it as the endpoint picker behind a Gateway API inference gateway |
| [Benchmarks](docs/benchmarks.md) | Full numbers and how to reproduce them |
| [When to use what](docs/comparison.md) | LoxyRouter vs nginx, LiteLLM, llama-swap, Olla |
| [Use cases](docs/use-cases.md) | "I have setup X — does this help?" |
| [Roadmap](docs/roadmap.md) | What's next |

## License

Apache 2.0, see [LICENSE](LICENSE).
