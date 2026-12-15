# Roadmap

What might come next. If one of these matters to you,
[open an issue](https://github.com/mageshkrishna/loxy-router/issues): real needs change the order.

## Next

| Idea | Why | Today |
|---|---|---|
| Queue per model | A full model should wait, not fail | [503 if another server has room](limits.md#queueing-looks-at-all-servers-together) |
| Any OpenAI-compatible server (`type: openai`) | llama.cpp, LM Studio and SGLang users can't use LoxyRouter | Only Ollama and vLLM |
| Warn about unknown settings | A typo is ignored silently | Check `/status` |
| Docker image for arm64 | Apple Silicon, Graviton, Raspberry Pi | Build it yourself |

## Benchmarks to run

| Question | Today |
|---|---|
| Does exact KV routing beat the hash with more than 2 GPUs? | No difference with 2 |
| How much does prefill/decode gain on GPUs? | Protocol checked on the simulator |
| Can LoRA routing also speed up the slowest requests? | It speeds up the median |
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
