# Comparison

Many tools sit between an app and an LLM. They solve different problems, so the first question isn't "which is best" but
"**what is my problem?**"

| Your problem | Use |
|---|---|
| I have one GPU and many models | **llama-swap** |
| I need OpenAI, Anthropic and others behind one API, with budgets and keys | **LiteLLM** |
| I have many kinds of local servers (LM Studio, llama.cpp, SGLang, ...) and want failover | **Olla** |
| I have identical servers with one model, and short prompts that differ | **nginx** or **HAProxy** |
| I have several Ollama or vLLM servers, and slow model loads or long shared prompts hurt | **LoxyRouter** |
| My servers are on networks that can't reach each other | **OpenZiti llm-gateway** |
| I run a large vLLM fleet on Kubernetes | **llm-d Router** or **vLLM production-stack** |

*Checked on 2026-12-15 against each project's README, documentation and, for Olla, llm-d and production-stack, parts of the source.
Projects move fast. If something is wrong, please [open an issue](https://github.com/mageshkrishna/loxy-router/issues).*

## On your own machines

| | nginx / HAProxy | [llama-swap](https://github.com/mostlygeek/llama-swap) | [Olla](https://github.com/thushan/olla) | [LiteLLM](https://github.com/BerriAI/litellm) | [OpenZiti llm-gateway](https://github.com/openziti/llm-gateway) | LoxyRouter |
|---|---|---|---|---|---|---|
| **Made for** | Any HTTP traffic | Many models on one machine | Reliable access to many kinds of local servers | One API for 100+ providers | Reaching models across networks | Choosing the fastest of your GPUs |
| **Picks a server by** | Connections, round-robin, hash | Model name | Priority, least connections or round-robin | Your rules: load, latency, cost and others | Weighted round-robin | Loaded model, cached prompt, measured speed, load |
| **Knows which models are in GPU memory** | no | yes, it starts them | not used for balancing | no | no | **yes** |
| **Same conversation, same server** | by cookie or IP | – | yes (off by default) | depends on setup | no | yes |
| **Same prompt start, same server** | no | – | yes, as a session key (off by default) | depends on setup | no | yes (on by default), with a limit when busy |
| **Guards GPU memory** | no | unloads models after a time | no | no | no | yes |
| **Queue with priorities** | no | – | not found | yes | no | yes |
| **Circuit breaker** | basic | – | yes | yes | passive failover | yes ([unreleased](README.md#versions)) |
| **Starts and stops model servers** | no | **yes** | no | no | no | no |
| **Model servers** | any | any it can start | **14 kinds** | **100+ providers** | OpenAI-compatible, OpenAI, Anthropic | Ollama, vLLM |
| **Merged model list** | no | yes | **yes** | **yes** | **yes** | [**no**](limits.md#model-lists-come-from-one-server) |
| **API translation** | no | no | Anthropic ↔ OpenAI | **many formats** | Anthropic ↔ OpenAI | no |
| **Web dashboard** | no | yes | yes | yes | no | no |
| **Keys, budgets, spending** | no | keys | no | **yes** | no | keys only |
| **Written in** | C | Go, one binary | Go, one binary | Python, Postgres for some features | Go, one binary | Go, one binary |

"Not found" means that we looked and didn't see it, not that it can't exist.

### What this means

**LoxyRouter or Olla?** They are the closest. Olla supports far more servers, merges model lists, and has a dashboard,
more documentation and more users. LoxyRouter looks deeper into fewer servers: which model is in memory, how fast each GPU
really is, how full the cache is. If models are always loaded and prompts are short, that depth brings you little, and Olla is the safer choice.
We have **not** benchmarked the two against each other.

**LoxyRouter or nginx?** With one model that is always loaded and short prompts, nginx is enough (turn off buffering for streaming). Once
servers hold different models, nginx sends requests to servers that must load first. That took 70 s instead of 1 s in [our test](benchmarks.md).

**LoxyRouter or llama-swap?** One machine: llama-swap. Several machines: LoxyRouter. You can also combine ideas: llama-swap manages processes, which LoxyRouter never does.

**LoxyRouter or LiteLLM?** Often both: apps → LiteLLM → LoxyRouter → GPUs. [Setup](../INTEGRATIONS.md#litellm).

## On Kubernetes

Here LoxyRouter works as an endpoint picker for a gateway ([unreleased](README.md#versions)).

| | [llm-d Router](https://github.com/llm-d/llm-d-router) | [vLLM production-stack](https://github.com/vllm-project/production-stack) | LoxyRouter |
|---|---|---|---|
| **What it is** | The main endpoint picker, with Envoy | A full vLLM stack with its own router | A small picker and proxy |
| **Prompt cache routing** | yes, estimated and exact | yes, several methods | yes, estimated and exact (experimental) |
| **LoRA routing** | yes | not checked | yes |
| **Prefill/decode split** | yes, also a separate encode step | yes | proxy mode only, never run on real GPUs |
| **Queue, priorities, fairness in gateway mode** | **yes** | – | **no** |
| **Predicts latency** | **yes** | not found | simple estimate |
| **Several replicas** | yes | not checked | yes, with Redis |
| **Extend it** | Many plugins, by config | Choose an algorithm | One Go interface |
| **Ollama** | not its focus | no | **yes** |
| **Outside Kubernetes** | not its focus | not its focus | **yes, same binary** |
| **Maturity** | Large team | Large community | One developer, tested with simulated pods |

**For a serious vLLM fleet on Kubernetes, start with llm-d.** LoxyRouter makes sense there if you want something small
enough to read in an afternoon, the same router on a laptop and in the cluster, or Ollama.

**agentgateway, Envoy Gateway, kgateway and Istio aren't competitors.** They are the front door, and LoxyRouter is the part that answers "which pod?".

## Where LoxyRouter is weak

- Only Ollama and vLLM.
- Model lists of several servers aren't merged.
- No dashboard, no API translation, no TLS.
- Small project with one maintainer and few users.
- Its newest features have little or no testing on real GPUs. [What is proven](limits.md#what-is-proven-and-what-isnt).
