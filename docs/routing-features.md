# Advanced routing: exact KV cache, LoRA, tenants, prefill/decode

> **Unreleased.** These features are in the source but not in v0.2.0. [How to get them](README.md#versions).

Four features for fleets of vLLM servers. Each one is off or harmless by
default and falls back to plain routing when the engine can't support it.

**Which one do I need?**

| Your problem | Feature |
|---|---|
| Cache hit rate is low although prompts repeat, with several GPUs under pressure | Exact KV-cache routing |
| Many adapters on one base model, and requests wait for adapter swaps | LoRA-aware routing |
| One team's jobs make everyone else wait | Tenant fairness |
| Running answers stutter whenever a long prompt arrives | Prefill/decode split |

**Some words.** *KV cache*: the server's stored work on a prompt, kept in GPU memory in *blocks* of 16 tokens.
*Prefill*: reading the prompt. *Decode*: writing the answer. *TTFT*: time to first token. *LoRA adapter*: a small add-on that specialises a base model.

| Feature | Turn on | Falls back to |
|---|---|---|
| [Exact KV-cache routing](#exact-kv-cache-routing) | `kv_events.enabled: true` + vLLM `--kv-events-config` | hash-based prefix routing |
| [LoRA-aware routing](#lora-aware-routing) | on by default (vLLM with `--enable-lora`) | load scoring |
| [Tenant fairness](#tenant-fairness) | send `X-Tenant`; optional `tenants:` weights | one shared FIFO per priority |
| [Prefill/decode split](#prefilldecode-disaggregation) | backends with `role: prefill` / `role: decode` | serving whole requests |

GPU results (2× L4): [benchmarks](benchmarks.md#v03-routing-features-2-l4).
In short: exact KV routing works on real vLLM but showed no gain over the hash
with 2 GPUs. LoRA affinity cut median TTFT 4–5× but worsened the tail. The P/D
split couldn't run on Modal (UCX sandbox limits) and is verified on the
simulator only.

## Exact KV-cache routing

**The problem with estimating.** Prefix routing (on by default) hashes the
start of the prompt and sends it to the same server every time. That is a
guess: it assumes the server still holds that prefix. Under cache pressure
the guess goes wrong. The server evicted the prefix to make room, or the load
bound sent the last few requests for it elsewhere, so a copy lives on a server
the hash never points at.

**What LoxyRouter does instead.** vLLM can publish an event for every KV block
it stores or evicts (ZMQ, msgpack). LoxyRouter subscribes to every server and
keeps a live index: *block → servers holding it*. For each request it:

1. Gets the request's token IDs from the server's own `/tokenize` endpoint
   (same tokenizer and chat template the engine will use; cached per prompt).
2. Walks the prompt block by block (16 tokens each by default) and finds, for
   each server, how many leading blocks it holds right now.
3. Sends the request to the server with the longest match, unless it is more
   than `max_load_skew` requests busier than the least-loaded server.
4. If every server reports events and none holds any of the prompt, the
   request goes to the least-loaded server. The hash is skipped there, because
   it would only be a guess.

**The hash chain.** vLLM's block hashes depend on a per-process random seed,
so two servers name the same block differently. LoxyRouter therefore builds
its own key from the token IDs that each `BlockStored` event carries:
`key(i) = H(key(i-1), tokens of block i)`, with the LoRA adapter name in the
root. vLLM's own hash is kept only to link an event to its parent block and to
apply removals.

**Correctness rules.**
- A small gap in an event stream's sequence numbers (up to 256 messages) keeps
  the rest of that server's view. vLLM announces a block only when it stores
  it, so after a reset a popular prompt that stays cached would be invisible
  until it is evicted. The cost is a possible stale entry: one slower request.
- A larger gap, or numbering that goes back (the engine restarted), empties that
  server's view.
- A block can have copies, for example on the GPU and in CPU memory. It counts
  as gone when the last copy is.
- Requests with images, audio, video or a `cache_salt` use hash-based prefix
  routing. vLLM keys those blocks on more than their tokens, so the index can't
  match them.
- `AllBlocksCleared` (for example from `/reset_prefix_cache`) empties the
  server.
- A block whose parent was never seen is ignored rather than guessed.

**Cost.** One `/tokenize` call per new prompt (about 1 ms on the same node,
then cached), plus a ZMQ subscription per server. Memory is about one map
entry per cached block in the fleet.

```yaml
kv_events:
  enabled: true
  port: 5557                 # default for every vllm backend
backends:
  - {name: gpu0, url: "http://10.0.0.1:8000", type: vllm}
  - {name: gpu1, url: "http://10.0.0.2:8000", type: vllm, kv_events_endpoint: "tcp://10.0.0.2:6000"}
```

```bash
vllm serve MODEL --enable-prefix-caching \
  --kv-events-config '{"enable_kv_cache_events":true,"publisher":"zmq","endpoint":"tcp://*:5557"}'
```

Check that it works: `scheduler_kv_index_blocks{backend=...}` on `/metrics`
should approach each server's cache size, and
`scheduler_route_decisions_total{reason="kvcache"}` should count up.

## LoRA-aware routing

vLLM can serve many LoRA adapters on one base model, but only `--max-loras`
of them can be in a batch at once. A server already running adapter `sql` adds
another `sql` request to its batch almost for free. A `fin` request on that
server has to wait for a free adapter slot, and with `max_loras=1` that means
waiting for the `sql` batch to drain.

LoxyRouter reads each server's adapters from `/v1/models` (entries with a
`parent`) and the adapters currently running from `vllm:lora_requests_info`.
Adapters in `waiting_lora_adapters` are queued for a slot, not loaded. The
scrape lags by up to an interval, so LoxyRouter also counts its own in-flight
requests per adapter per server. A burst for two adapters therefore splits
from the very first request.

For an adapter request, among servers within `max_load_skew` of the
least-loaded, it keeps the best tier:

1. servers with the adapter loaded,
2. servers with a free adapter slot,
3. everyone else.

Within that tier the usual KV, prefix and load rules pick the server. The
route reason is `lora`.

On the simulator, two adapters on two servers with one slot each: without
this, each server ran a 60/40 mix of the adapters. With it, each server serves
one adapter (100%).

## Tenant fairness

Without fairness one team's batch job fills the queue, and everyone else waits
behind it in FIFO order. LoxyRouter's admission gate does **weighted fair
queuing** within each priority:

- Each request gets a virtual finish tag:
  `max(virtual clock, tenant's last tag) + cost / weight`.
- A freed slot goes to the smallest tag in the highest non-empty priority.
- **Cost** is the request's estimated tokens: prompt bytes / 4 + `max_tokens`
  (256 if unset). A tenant sending 10× bigger requests is charged 10× more.
- An idle tenant starts at the current virtual clock, so it earns no credit
  for its idle time. That stops a tenant from saving up a burst.
- `max_inflight` optionally caps a tenant's running requests. A capped tenant
  waits while others pass it.

```yaml
tenants:
  header: X-Tenant          # default
  weights: {search: 3, batch-eval: 1}
  max_inflight: {batch-eval: 8}
```

On the simulator: one tenant floods with 16 concurrent workers while another
sends single requests. The light tenant's median latency went from 460–538 ms
(sharing a FIFO) to 104–171 ms (own tenant).

Fairness applies in proxy mode. In endpoint-picker mode the gateway owns
admission.

## Prefill/decode disaggregation

Prefill (reading the prompt) is compute-bound and bursty. Decode (generating
tokens) is memory-bandwidth-bound and steady. On a shared GPU, every long
prompt that arrives pauses the token streams already running on it, which
shows up as spikes in inter-token latency. Splitting the phases across GPUs
removes that interference.

With backends marked `role: prefill` and `role: decode`, LoxyRouter turns each
`/v1/chat/completions` and `/v1/completions` request into two calls (the same
protocol as vLLM's reference proxy):

1. **Prefill server:** the request with `max_tokens: 1`, `stream: false` and
   `kv_transfer_params: {do_remote_decode: true}`. vLLM computes and keeps the
   KV cache, and answers with where it lives. The prefill server is picked by
   the full scheduler, so exact KV and prefix routing apply where they matter
   most.
2. **Decode server:** the client's original request plus those
   `kv_transfer_params`. It pulls the KV blocks over NIXL and streams the
   answer back to the client.

Both calls share one `X-Request-Id`.

- If phase 1 fails, or the prefill server has no KV connector, the request is
  served whole by a decode server: slower, but never lost. This is counted in
  `scheduler_pd_requests_total{outcome="prefill_failed"}`.
- Prefill servers never receive whole requests.

```yaml
backends:
  - {name: p0, url: "http://10.0.0.1:8000", type: vllm, role: prefill}
  - {name: d0, url: "http://10.0.0.2:8000", type: vllm, role: decode}
```

```bash
vllm serve MODEL --kv-transfer-config '{"kv_connector":"NixlConnector","kv_role":"kv_both"}'
```

Limits:
- Proxy mode with static backends only. Discovered pods have no role yet.
- One prefill call per request. Decode retries don't re-run prefill.
- `kv_transfer_params` and similar fields (`bootstrap_host`, ...) tell an engine
  which host to pull KV cache from, so LoxyRouter removes them from client
  requests. In endpoint-picker mode such requests get a 400.

## Testing locally without a GPU

[llm-d-inference-sim](https://github.com/llm-d/llm-d-inference-sim) emulates
vLLM's KV events, `/tokenize`, LoRA metrics and `kv_transfer_params`:

```bash
SIM=/path/to/llm-d-inference-sim test/local/run.sh       # hash vs exact A/B
SIM=/path/to/llm-d-inference-sim test/local/features.sh  # P/D, LoRA, fairness checks
```
