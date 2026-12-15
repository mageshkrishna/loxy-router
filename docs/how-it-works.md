# How LoxyRouter picks a server

An LLM server isn't like a web server. Three things make one GPU much faster than another for the *same* request:

1. **The model is already loaded.** Loading takes 25–120 seconds.
2. **The prompt is already cached.** The server can skip reading it again.
3. **It isn't busy.**

LoxyRouter checks these in order for every request.

```mermaid
flowchart TD
    R[Request] --> F["Keep servers that are up, healthy,<br/>have the model and a free slot"]
    F -- none --> E[503]
    F --> PL{Plugin has an answer?}
    PL -- yes --> GO[Claim a slot and send]
    PL -- no --> C{Conversation pinned<br/>to a loaded server?}
    C -- yes --> GO
    C -- no --> LO["LoRA request? Keep servers<br/>with the adapter loaded"]
    LO --> K{Exact KV index on, and<br/>a server holds this prompt?}
    K -- yes, not too busy --> GO
    K -- no --> X{Server that owns<br/>this prompt start?}
    X -- yes, not too busy --> GO
    X -- no --> S[Shortest expected wait]
    S --> GO
```

The rule that decided is counted in `scheduler_route_decisions_total{reason=...}`.

## 1. Which servers can take it

A server is left out if any of these is true:

- Its health check fails, or it refused a connection since the last check.
- Its `models:` list doesn't include the model. An empty list means "any model".
- All its slots are in use (`max_concurrent`).
- It failed three times in a row and is resting ([details](failure-handling.md#circuit-breaker)).

If nothing is left, the answer is `503 no available backend`.

**Model names** are compared without upper/lower case, and a missing tag means `:latest`. So `Llama3.2` and `llama3.2:latest` are the same model.

## 2. Same conversation, same server (`affinity`)

If the client sends `X-Conversation-Id`, the next turn goes to the server that answered the last one, because that server
still has the conversation cached. This applies only while the model is loaded there and memory is below 90%. A pin
is forgotten after 10 minutes without use.

## 3. LoRA adapter already loaded (`lora`, unreleased)

For a LoRA request, servers that already run that adapter are kept and the others are dropped. If no server has it, those with a
free adapter slot are kept. The next rules then choose among them. [Details](routing-features.md#lora-aware-routing).

## 4. Prompt already cached (`kvcache` or `prefix`)

Model servers keep the work they did on recent prompts. A request that starts with the same text skips that work, so the
first token arrives sooner. But each GPU has its own cache, so the request has to reach the right GPU.

**By hash (`prefix`, on by default).** LoxyRouter takes the model name and the first 1 KB of the prompt, and computes a
hash. Each server gets a score from that hash, and the highest wins (*rendezvous hashing*). This has two useful properties:

- The same prompt start always gives the same server, without storing anything.
- When a server leaves, only *its* prompts move. All others stay where their cache is.

**By real cache contents (`kvcache`, optional, unreleased).** vLLM can report what it stores and evicts, so LoxyRouter
knows instead of guessing. [Details](routing-features.md#exact-kv-cache-routing).

**The busy limit.** If the chosen server has more than 4 requests (`max_load_skew`) above the least busy one, the cache
hit isn't worth the wait and the next rule decides. Otherwise one popular system prompt would overload one GPU.

## 5. Shortest expected wait (`score`)

Each remaining server gets an estimate in milliseconds. `request time` is 256 tokens × that server's speed per token.

| Server | Estimate |
|---|---|
| Model loaded | (requests ahead + 1) × request time |
| Model not loaded | 25 s × (1 + share of memory used) + requests ahead × request time |

**Example.** Both servers need 20 ms per token, so a request takes about 5 s.

| | Requests ahead | Estimate |
|---|---|---|
| GPU 1, model loaded | 3 | 4 × 5 s = **20 s** ← wins |
| GPU 2, model not loaded, empty | 0 | 25 s |

With 5 requests ahead on GPU 1, the estimate is 30 s and GPU 2 wins. Loading the model there is now worth it.

Details that matter:

- **Speed is measured.** It is a moving average of the time per generated token. Loading and prompt reading aren't counted, so one slow cold start doesn't make a GPU look slow. Until something is measured, 20 ms is assumed.
- **Memory counts when loading.** Loading onto a full GPU pushes out another model, so it costs up to twice as much.
- **vLLM always counts as loaded.** It loads its model at startup.
- **Equal servers take turns.**

### Memory guard

Servers above 90% memory are avoided.

- **Ollama:** a hard stop. If all are above 90%, the request gets a 503, because real GPU memory can run out. You must set `vram_total_mb`, otherwise LoxyRouter doesn't know the total.
- **vLLM:** only a preference. Its number is KV-cache use, which is normally high under load. vLLM queues requests instead of crashing.

## 6. Claim a slot

The slot is claimed in one atomic step. If another request took the last slot a moment earlier, LoxyRouter picks again.
With Redis, the step happens there, so the limit holds across all replicas.

How many slots does a server have if `max_concurrent` isn't set?

| Server | Slots |
|---|---|
| vLLM | 20 |
| Ollama, nothing loaded yet, or `vram_total_mb` not set | 4 (2 on CPU) |
| Ollama with `vram_total_mb` | free memory ÷ 10% of the largest loaded model, between 1 and 32 (half on CPU) |

These are rough. Set `max_concurrent` yourself if you can.

## Your own rule

`SchedulerPlugin` is a one-method Go interface that runs before rules 2–5. See [Integrations](../INTEGRATIONS.md#custom-routing-plugin).
