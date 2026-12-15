# Roadmap

What is missing, and what might come next. No dates and no promises. If one of these blocks you,
[open an issue](https://github.com/mageshkrishna/loxy-router/issues): real needs change the order.

Already built but not released: see *Unreleased* in the [changelog](../CHANGELOG.md).

## Gaps that users meet first

| Idea | Why | Today |
|---|---|---|
| Merge `GET /v1/models` and `/api/tags` from all servers | Open WebUI and others fill their menus from it | [One server answers, or 503](limits.md#model-lists-come-from-one-server) |
| Queue per model | A full model should wait, not fail | [503 if another server has room](limits.md#queueing-looks-at-all-servers-together) |
| Any OpenAI-compatible server (`type: openai`) | llama.cpp, LM Studio and SGLang users can't use LoxyRouter | Only Ollama and vLLM |
| Warn about unknown settings | A typo is ignored silently | Check `/status` |
| Docker image for arm64 | Apple Silicon, Graviton, Raspberry Pi | Build it yourself |

## Proof still needed

| Question | Today |
|---|---|
| Does exact KV routing beat the hash with more than 2 GPUs? | No difference with 2 |
| Does prefill/decode help on real GPUs? | Only checked with a simulator |
| Why does LoRA routing make the slowest requests slower? | Seen, not explained |
| How does it compare with Olla and nginx under the same load? | Not measured |

## Later

- Reload the config without a restart.
- Weights for servers of different sizes. Measured speed covers a part of this.
- Discovered pods with a prefill or decode role.
- Configurable memory guard and model load time.

## Not planned

| Idea | Why not | Use instead |
|---|---|---|
| Cloud providers, budgets, virtual keys | A different problem | LiteLLM |
| Choosing a model by content | Belongs in a gateway | LiteLLM, OpenZiti llm-gateway |
| Starting and stopping model servers | Work for a process manager | llama-swap, systemd |
| Sending each request to two servers | Doubles the GPU load | Your app |
| Private networks between sites | Network layer | Tailscale, OpenZiti |
