# LoxyRouter use cases

Practical guide: "I have X setup — does LoxyRouter help?"

---

## Use cases solved today

### 1. Multiple machines, large models, you want warm hits

**Setup:** 2–N machines each running Ollama or vLLM. Models are large (7B+). Not every model fits on every machine simultaneously.

**Problem:** A naive load balancer (nginx, round-robin) doesn't know which machine has the model loaded. Requests hit cold backends and wait 25–120 s for the model to load into VRAM.

**What LoxyRouter does:** Polls each backend every few seconds. When a request comes in for `qwen3:32b`, it routes to the machine that already has it warm. If none are warm, it picks the machine with the most free VRAM — least likely to evict something else.

**Measured result (qwen3:32b on NVIDIA A40):** truly cold = 70 s, warm hit = ~1 s, warm failover = 2.9 s.

---

### 2. One box, multiple GPUs, Ollama only uses one of them

**Setup:** A single machine with 2–4 GPUs. Ollama by default runs on one GPU.

**Problem:** Ollama does not natively distribute one model across multiple GPUs for most models. The standard workaround (from the Ollama maintainers in [#9054](https://github.com/ollama/ollama/issues/9054)) is to run one Ollama server per GPU with a routing proxy in front. A model-unaware proxy causes constant cold reloads.

**What LoxyRouter does:** Acts as that routing proxy. Routes each request to the GPU that already has the model warm. Copy-paste setup: [`examples/multi-gpu-ollama`](../examples/multi-gpu-ollama).

---

### 3. vLLM fleet, burst traffic, newly scaled pods sitting idle

**Setup:** Multiple vLLM instances. Burst traffic overwhelms some instances while others are underloaded or newly started.

**Problem:** Standard round-robin routes new requests to hot pods (already backlogged) because it doesn't read vLLM's queue depth.

**What LoxyRouter does:** Reads `num_requests_waiting` and `num_requests_running` from vLLM's `/metrics` endpoint. Routes new requests to the least-loaded instance.

**Honest limitation:** LoxyRouter routes *incoming* requests only — it cannot move requests already queued on a hot pod. Also requires static backend config (see [not yet solved](#not-yet-solved)).

---

### 4. Mixed Ollama + vLLM fleet

**Setup:** Some backends run Ollama, others run vLLM. You want a single endpoint.

**What LoxyRouter does:** Handles both. Set `type: vllm` for vLLM backends, omit or set `type: ollama` for Ollama. Each backend is polled differently — Ollama via `/api/ps`, vLLM via `/metrics` + `/v1/models`.

---

### 5. Multi-turn conversations — keep KV cache on the same backend

**Setup:** A chat application where each conversation spans multiple requests. LLMs cache conversation context (KV cache) in VRAM. Re-routing mid-conversation means the new backend recomputes the full context from scratch.

**What LoxyRouter does:** Pass `X-Conversation-Id: <id>` on each request. LoxyRouter pins subsequent requests in the same conversation to the backend that handled the first one.

---

### 6. VRAM overload protection

**Setup:** Any fleet where a backend could OOM if too many large requests land on it simultaneously.

**What LoxyRouter does:** Tracks live VRAM usage per backend. Rejects requests with a fast 503 *before* the backend OOMs, rather than letting the backend crash and take down ongoing requests with it.

---

## Use cases not yet solved

These are real problems LoxyRouter does not cover today. They are on the roadmap — knowing which gaps matter most shapes what gets built next. [Open an issue](https://github.com/mageshkrishna/loxy-router/issues) if one of these is blocking you.

---

### Dynamic backend discovery (Kubernetes autoscaling)

**The ask:** You use Kubernetes and your vLLM or Ollama pods scale up and down automatically. You want LoxyRouter to discover new pods without manual config updates.

**Why it's not solved yet:** LoxyRouter requires static backend config. When a new pod spins up, it doesn't appear in the routing pool until you edit the config and restart.

**What it would take:** Watch a Kubernetes Service or DNS name; auto-register pods as they become Ready, auto-remove them when they terminate.

---

### Generic OpenAI-compatible backends (llama.cpp, LM Studio, Koboldcpp)

**The ask:** You run a backend that speaks the OpenAI `/v1/chat/completions` API but is not Ollama or vLLM. You want LoxyRouter in front of it.

**Why it's not solved yet:** LoxyRouter polls Ollama-specific (`/api/ps`) or vLLM-specific (`/metrics`) endpoints for warmth and VRAM data. A generic backend type with no warmth data would fall back to load-only routing.

**What it would take:** A third backend type that uses `/v1/models` for model discovery and falls back gracefully when no warmth signal exists.

---

### Semantic routing (route by request content)

**The ask:** "Coding questions go to the code model, general questions go to the small fast model, anything about legal goes to the big accurate model" — routing decisions based on what the user is asking, not just which model they named.

**Why it's not solved yet:** LoxyRouter routes by model name and backend state (warmth, VRAM, load). It does not inspect request content. [OpenZiti llm-gateway](https://github.com/openziti/llm-gateway) already does this if you need it today.

**What it would take:** A configurable rules engine that classifies request content and rewrites the target model before the warmth-routing step.

---

### Request rebalancing (drain a hot pod's existing queue)

**The ask:** A pod is overloaded with 20 queued requests. A new pod is idle. Move some of the queued requests to the new pod.

**Why it's not solved yet:** LoxyRouter routes *incoming* requests at dispatch time. Once a request is queued inside a backend, LoxyRouter has no visibility into it and no mechanism to cancel and re-route it.

**What it would take:** The backend would need to support request cancellation and re-injection. vLLM has some preemption support; Ollama does not.

---

### Horizontal proxy scaling

**The ask:** The proxy itself is your bottleneck. You want to run multiple LoxyRouter instances behind a load balancer.

**Why it's not solved yet:** LoxyRouter holds all state (EWMA latency, inflight counts, conversation affinity) in memory in a single process. Two instances would have inconsistent views of backend state.

**What it would take:** A shared state store (Redis or similar) to synchronize backend state across instances.

---

### Zero-trust networking (reach backends without open ports)

**The ask:** Your Ollama instances are on different private networks or machines you don't control. You want to connect them without opening firewall ports or setting up a VPN.

**Why it's not solved yet:** LoxyRouter connects to backends over plain HTTP. It assumes direct network reachability. [OpenZiti llm-gateway](https://github.com/openziti/llm-gateway) supports this today via zrok.

**What it would take:** Integration with an overlay networking layer (WireGuard, Tailscale, OpenZiti, etc.) for backend connections.
