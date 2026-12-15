<div align="center">

# LoxyRouter

**A smart router for your own LLM servers.**<br>
Put it in front of several Ollama or vLLM machines. It sends every request to the GPU that can answer fastest.

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)](https://go.dev)
[![Single binary](https://img.shields.io/badge/deploy-single%20binary-success)](#quickstart)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue)](LICENSE)

</div>

Your app changes one URL. LoxyRouter decides which GPU gets each request.

**Good fit:** several Ollama or vLLM servers, where loading models is slow or prompts are long and repeated.<br>
**Not a fit:** one GPU, or cloud models. [What to use instead](docs/comparison.md)

---

## Architecture

### Single binary

LoxyRouter sits between your apps and your GPU servers, on a laptop, a GPU box or a VM.

<p align="center"><img src="docs/architecture.svg" alt="Apps send a request to LoxyRouter. It checks it, queues it if all servers are full, picks a server and streams the answer back. In the background it reads the state of every server." width="900"></p>

### Kubernetes (unreleased)

Your inference gateway carries the traffic and asks LoxyRouter which pod to use. The picking rules are the same.

<p align="center"><img src="docs/architecture-kubernetes.svg" alt="The gateway asks LoxyRouter which pod to use, then sends the request to that pod. LoxyRouter watches pods through the Kubernetes API and can share counts through Redis." width="900"></p>

### Supported setups

| Setup | Notes |
|---|---|
| One machine, several GPUs | One Ollama per GPU. [Example](examples/multi-gpu-ollama) |
| Several machines, Ollama and vLLM mixed | List them in `config.yaml` |
| Behind LiteLLM | LiteLLM picks the provider, LoxyRouter the GPU |
| Kubernetes, with or without an inference gateway † | Helm chart. [Guide](docs/kubernetes.md) |
| Several LoxyRouter replicas † | Shared state in Redis |
| Prefill and decode on separate GPUs † | Experimental |

Binaries for Linux and macOS (amd64, arm64) and Windows (amd64). The Docker image is amd64 only. Diagrams of each setup: [Architecture](docs/architecture.md#supported-setups).

† **Unreleased:** in the source, but not in the v0.2.0 download. [How to use it now](docs/README.md#versions).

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
| Prompt-aware routing | 2× L4, vLLM, one run | **54% faster** first token (measured on the server), **31% more** requests/s |
| Model-aware routing | 4× A40, Ollama | **70 s** cold load → **~1 s** warm hit |
| Failover | A40 | dead backend → other warm GPU in **2.9 s** |
| Router overhead | A40 | **+8 ms** |

Full setup, what didn't help, and how to reproduce it: **[Benchmarks](docs/benchmarks.md)**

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
    models: [your-model-name]   # always list the model of a vLLM server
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
   For vLLM servers, always set `models:` to the names from GET /v1/models.
   Use the format in docs/configuration.md of that repo.
4. Start it: `loxy-router -config config.yaml` (listens on :8080).
5. Verify: GET http://localhost:8080/status must show every backend as "up",
   then send one test chat request to http://localhost:8080/v1/chat/completions.
6. Find where my app sets its LLM base URL and change it to http://localhost:8080
   (keep the /v1 path if the app uses one). Show me the diff before saving.
7. If LoxyRouter will be reachable from other machines, add `api_keys` and `backend_api_key` to the config.

Tell me what you found and changed at each step.
```

---

## Features

† = [unreleased](docs/README.md#versions)

**Choosing the GPU**

| Feature | What it means |
|---|---|
| **Model-aware** | Sends the request where the model is already loaded, so you skip the 25–120 s load. |
| **Prompt-aware** | Requests with the same prompt start go to the GPU that cached it. |
| **Conversation pinning** | Send `X-Conversation-Id` and every turn goes to the same GPU. |
| **Learns real speed** | Measures how fast each GPU writes tokens. One slow model load doesn't count against it. |
| **Smart spillover** | If the right GPU is too busy, loading the model on a free one can be faster. LoxyRouter compares both. |
| **LoRA-aware** † | Keeps each adapter on GPUs that already have it loaded. |
| **Exact KV-cache routing** † | Follows vLLM's cache events instead of estimating. Experimental, no gain measured yet. |
| **Prefill/decode split** † | Reads the prompt on one server and writes the answer on another. Experimental, not yet run on real GPUs. |

**Staying up**

| Feature | What it means |
|---|---|
| **Hard limit per GPU** | `max_concurrent` is never exceeded, even when many requests arrive at once. |
| **Memory guard** | Avoids GPUs above 90% memory. |
| **Priority queue** | When all GPUs are full, `interactive` goes before `batch` and `background`. |
| **Failover** | If a server doesn't answer, the next best one is tried. |
| **Circuit breaker** † | A server that keeps failing is rested for 15 s, then tested. |
| **No silent half answers** † | If a GPU dies mid-answer, the client gets an error, not a reply that looks finished. |
| **Tenant fairness** † | One team's batch job can't starve everyone else. |
| **Graceful shutdown** | Running answers are finished before it exits. |

**Running it**

| Feature | What it means |
|---|---|
| **Drop-in** | Speaks the OpenAI (`/v1`) and Ollama (`/api`) APIs. |
| **One binary** | No database needed. Finds a local Ollama by itself. |
| **Monitoring** | Prometheus metrics, a `/status` page, and the reason for every routing decision. |
| **API keys** | One set for clients, another for your GPU servers. [How they work](docs/security.md#two-kinds-of-keys) |
| **Kubernetes** † | Endpoint picker for inference gateways, pod discovery, Redis, Helm chart. |

### Know before you start

- Only **Ollama and vLLM** servers.
- Model lists (`GET /v1/models`) [aren't merged](docs/limits.md#model-lists-come-from-one-server). This affects model menus, for example in Open WebUI.
- Waiting works across all servers, [not per model](docs/limits.md#queueing-looks-at-all-servers-together).
- No TLS. Put a proxy in front if it is reachable from outside.

All of them: [Limits](docs/limits.md).

---

## Documentation

| Understand | Run | Decide |
|---|---|---|
| [Architecture](docs/architecture.md) | [Configuration](docs/configuration.md) | [Comparison](docs/comparison.md) with nginx, Olla, LiteLLM, llm-d |
| [How it works](docs/how-it-works.md) | [HTTP API](docs/api.md) | [Use cases](docs/use-cases.md) |
| [Advanced routing](docs/routing-features.md) | [Kubernetes](docs/kubernetes.md) | [Benchmarks](docs/benchmarks.md) |
| [Failure handling](docs/failure-handling.md) | [Monitoring](docs/monitoring.md) | [Roadmap](docs/roadmap.md) |
| [Limits](docs/limits.md) | [Security](docs/security.md) | [Changelog](CHANGELOG.md) |
| | [Troubleshooting](docs/troubleshooting.md) | [Contributing](CONTRIBUTING.md) |
| | [Integrations](INTEGRATIONS.md): Open WebUI, Continue, SDKs | |

## License

Apache 2.0, see [LICENSE](LICENSE).
