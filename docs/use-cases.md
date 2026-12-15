# Use cases

Find your setup. Each one says what you gain, how to configure it, and what to watch out for.

| Setup | Does it help? |
|---|---|
| [Several machines, large models](#several-machines-large-models) | **A lot** |
| [One machine, several GPUs with Ollama](#one-machine-several-gpus-with-ollama) | **A lot** |
| [Agents or RAG with long shared prompts](#agents-or-rag-with-long-shared-prompts) | **A lot**, if the prompts don't all fit in one GPU's cache |
| [Chat app](#chat-app) | Yes |
| [Live users and batch jobs together](#live-users-and-batch-jobs-together) | Yes |
| [Ollama and vLLM mixed](#ollama-and-vllm-mixed) | Yes, with care |
| [Many LoRA adapters](#many-lora-adapters) | For most requests. The slowest got slower |
| [vLLM on Kubernetes](#vllm-on-kubernetes) | Yes, but compare with llm-d |
| One GPU, or one always-loaded model with short prompts | [Hardly](#when-you-dont-need-it) |

## Several machines, large models

**Problem.** Not every model fits on every machine. A normal load balancer sends requests to machines where the model isn't loaded, and each time you wait 25–120 s.

**What you get.** Requests go where the model already is. If it is loaded nowhere, the server with the most free memory is preferred. If the right server is overloaded, loading elsewhere is considered.

```yaml
backends:
  - {name: box-1, url: "http://10.0.0.1:11434", vram_total_mb: 49152}
  - {name: box-2, url: "http://10.0.0.2:11434", vram_total_mb: 49152}
```

**Measured** (qwen3:32b, A40): 70 s cold, about 1 s loaded.

**Watch out.** Without `vram_total_mb`, memory isn't considered.

## One machine, several GPUs with Ollama

**Problem.** Ollama doesn't load the same model twice, even with idle GPUs ([ollama#9054](https://github.com/ollama/ollama/issues/9054)).

**What you get.** Run one Ollama per GPU and let LoxyRouter spread requests. Ready-made: [`examples/multi-gpu-ollama`](../examples/multi-gpu-ollama).

## Agents or RAG with long shared prompts

**Problem.** Each agent has a long system prompt. Every GPU tries to cache all of them, they don't fit, and they are read again and again.

**What you get.** Each prompt gets its "home" GPU. Nothing to configure.

**Measured** (12 agents with 6k tokens each, 2× L4): cache hits from 71% to 91%, first token 54% faster on the server, 31% more requests per second.

**Watch out.** If all prompts fit into every GPU's cache, the gain is small (88% to 92% hits). For RAG, put the fixed part first and the retrieved documents after it.

## Chat app

**Problem.** If turn 2 lands on another GPU, the whole conversation is read again.

**What you get.** Send `X-Conversation-Id` and all turns go to one server. Without the header, prompt routing often does the same.

## Live users and batch jobs together

**Problem.** A nightly job fills the queue, and people wait.

**What you get.** When all servers are full, `X-Priority: interactive` goes before `batch` and `background`. With `X-Tenant` ([unreleased](README.md#versions)), teams share fairly within a priority.

**Watch out.** Running requests aren't interrupted, so a long batch answer keeps its slot until it finishes. To always keep slots free for people, limit the batch tenant with `max_inflight`.

## Ollama and vLLM mixed

```yaml
backends:
  - {name: small, url: "http://10.0.0.1:11434", type: ollama, models: ["llama3.2:1b"]}
  - {name: big, url: "http://10.0.0.2:8000", type: vllm, models: [qwen3-32b]}
```

**Watch out.** Use the OpenAI paths (`/v1/...`), since vLLM doesn't have `/api/...`. Always list the models of vLLM. With such lists,
[`GET /v1/models` doesn't work](limits.md#model-lists-come-from-one-server).

## Many LoRA adapters

**Problem.** A vLLM server can run only `--max-loras` adapters at once. Mixing adapters means waiting for a swap.

**What you get** ([unreleased](README.md#versions)). Requests go where the adapter is already loaded.

**Measured** (2 adapters, 2× L4): the median first token was 4–5 times faster. The slowest 5% got **slower** and total throughput stayed the same. [Details](benchmarks.md#lora-adapter-affinity).

## vLLM on Kubernetes

**What you get** ([unreleased](README.md#versions)). LoxyRouter tells your inference gateway which pod to use, and follows pods as they come and go. [Guide](kubernetes.md).

**Watch out.** Tested with simulated pods. For a large fleet, look at [llm-d](comparison.md#on-kubernetes) first.

## When you don't need it

- **One GPU.** There is nothing to choose.
- **One model, always loaded everywhere, short prompts.** Every server is equally good, so nginx does the job.
- **Cloud models only.** LoxyRouter works with your own servers.

## Not possible today

| You want | Status |
|---|---|
| llama.cpp, LM Studio, SGLang | Not supported. [Roadmap](roadmap.md). Olla does this now |
| Move waiting requests from a busy GPU to a free one | Not possible once the model server has them |
| Choose the model from the question | Not planned. LiteLLM and OpenZiti llm-gateway can |
| Servers behind NAT | Use Tailscale, WireGuard or OpenZiti, and give LoxyRouter those addresses |
