# How LoxyRouter picks a backend

```mermaid
flowchart TD
    R[Request arrives] --> F[Keep backends that are up,<br/>serve the model, and are under 90% VRAM/KV]
    F --> C{Conversation pinned?<br/>X-Conversation-Id}
    C -- yes, still warm --> P[Send there]
    C -- no --> X{Seen this prompt start?}
    X -- yes, and that GPU isn't overloaded --> P
    X -- no --> S[Score every backend by<br/>expected wait + cold-load cost]
    S --> P
```

## 1. Filter

Drop backends that are down, don't serve the model, or are above 90% VRAM
(for vLLM: 90% KV cache). A fast 503 beats an out-of-memory crash that kills
every request on that GPU.

## 2. Conversation pin (optional)

If the client sends `X-Conversation-Id`, follow-up turns go back to the backend
that served the last turn, as long as the model is still loaded there.

## 3. Prefix routing

LLM servers cache the work they did on recent prompts (vLLM prefix caching,
SGLang radix cache, llama.cpp slots). A request that starts with a cached
prompt skips most of the "read the prompt" step, so the first token comes much sooner.

But each GPU has its own cache. LoxyRouter:

1. Takes the first 1 KB of the prompt (system prompt + earliest messages) plus the model name.
2. Hashes it and picks a backend with **rendezvous hashing**. The same prompt start always maps to the same GPU,
   and if a GPU leaves, only *its* prompts move.
3. Only considers GPUs that have the model loaded and aren't near memory limits.
4. **Load bound:** if that GPU has more than 4 requests above the least-busy one, it gives up the cache hit
   and routes by load instead. A popular system prompt can't overload one GPU.

No client changes, no headers. See it in `/metrics` as `scheduler_route_decisions_total{reason="prefix"}`.

## 4. Score

Every remaining backend gets an expected-wait estimate:

- **Model loaded:** `(requests ahead + 1) × time per request`
- **Model not loaded:** `cold-load penalty (~25 s) + requests ahead × time per request`

Lowest wait wins. So a loaded GPU wins unless it's badly overloaded, and then an idle GPU is worth the load time.
Time per request comes from measured **decode speed only**, so a GPU that just did a slow cold load
isn't wrongly marked as slow.

## 5. Reserve

The chosen backend's slot is claimed atomically under its `max_concurrent` cap. If another request grabbed the
last slot first, LoxyRouter picks again. The cap is never exceeded. If the backend is unreachable, it retries
on the next best one.

## Architecture

<p align="center"><img src="../loxyrouter.png" alt="LoxyRouter architecture" width="760"></p>

A background scraper reads each backend's `/api/ps` (Ollama) or `/metrics` (vLLM) every 2 s into an in-memory
store. The scheduler reads from that store. Backends need no changes.

## Design choices

- **One binary.** No database, sidecar or Kubernetes required.
- **Transparent.** Request and response bodies pass through untouched.
- **Pull, don't push.** LoxyRouter scrapes backends; stock Ollama and vLLM work as-is.
- **Fail toward working.** Every preference (pin, prefix, warmth) falls back to plain load routing, never to an error.
- **Custom routing:** implement the one-method `SchedulerPlugin` to override placement for any model.
