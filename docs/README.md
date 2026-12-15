# LoxyRouter documentation

New here? Read [Architecture](architecture.md), then [How it works](how-it-works.md). That is about 10 minutes.

**Understand it**

| Page | Answers |
|---|---|
| [Architecture](architecture.md) | What are the parts? Which setup fits me: single binary, Docker, Kubernetes, several replicas? Which platforms are supported? |
| [How it works](how-it-works.md) | How is a server chosen for each request? |
| [Advanced routing](routing-features.md) | Exact KV-cache routing, LoRA, tenant fairness, prefill/decode |
| [Failure handling](failure-handling.md) | What happens when a server is down, hangs or dies in the middle of an answer? |
| [Limits](limits.md) | What should I know when planning? What are the fixed numbers? |

**Run it**

| Page | Answers |
|---|---|
| [Configuration](configuration.md) | Every option, default, flag and environment variable |
| [HTTP API](api.md) | Endpoints, headers, status codes |
| [Kubernetes](kubernetes.md) | Gateway mode, Helm, discovery, scaling |
| [Helm chart](../charts/loxy-router/README.md) | Chart values |
| [Security](security.md) | Keys, what to expose, what not to trust |
| [Monitoring](monitoring.md) | Metrics, logs, alerts |
| [Troubleshooting](troubleshooting.md) | Symptom, cause, fix |
| [Integrations](../INTEGRATIONS.md) | Open WebUI, Continue, SDKs, LiteLLM |

**Decide**

| Page | Answers |
|---|---|
| [Comparison](comparison.md) | LoxyRouter next to nginx, llama-swap, Olla, LiteLLM, llm-d and others |
| [Use cases](use-cases.md) | "I have setup X. Does this help?" |
| [Benchmarks](benchmarks.md) | What was measured, and on what |
| [Roadmap](roadmap.md) | What might come next |

**Work on it:** [Contributing](../CONTRIBUTING.md) · [Changelog](../CHANGELOG.md) · [End-to-end tests](../test/e2e/README.md)

## Versions

These pages describe the source code on `main`, which can be ahead of the latest release. The [changelog](../CHANGELOG.md) says
what each version has. The version you run is in the first log line.

To run the newest code, build it:

```bash
git clone https://github.com/mageshkrishna/loxy-router && cd loxy-router
go build -o loxy-router .                       # binary
docker build -t YOUR_REGISTRY/loxy-router:dev . # image
```
