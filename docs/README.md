# LoxyRouter documentation

New here? Read [Architecture](architecture.md), then [How it works](how-it-works.md). That is about 10 minutes.

**Understand it**

| Page | Answers |
|---|---|
| [Architecture](architecture.md) | What are the parts? Which setup fits me: single binary, Docker, Kubernetes, several replicas? Which platforms are supported? |
| [How it works](how-it-works.md) | How is a server chosen for each request? |
| [Advanced routing](routing-features.md) | Exact KV-cache routing, LoRA, tenant fairness, prefill/decode |
| [Failure handling](failure-handling.md) | What happens when a server is down, hangs or dies in the middle of an answer? |
| [Limits](limits.md) | What can't it do? What are the fixed numbers? |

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
| [Benchmarks](benchmarks.md) | What was measured, on what, and what didn't work |
| [Roadmap](roadmap.md) | What is missing and what might come next |

**Work on it:** [Contributing](../CONTRIBUTING.md) · [Changelog](../CHANGELOG.md) · [End-to-end tests](../test/e2e/README.md)

## Versions

<a id="versions"></a>These pages describe the **current source code**. The latest release is **v0.2.0**, which is older.
Anything marked **unreleased** is in the source but not in v0.2.0: the downloaded binary, the `:latest` Docker image and
`go install ...@latest` don't have it. The [changelog](../CHANGELOG.md) has the full list.

To use unreleased features, build from source:

```bash
git clone https://github.com/mageshkrishna/loxy-router && cd loxy-router
go build -o loxy-router .                      # binary
docker build -t YOUR_REGISTRY/loxy-router:dev . # image, for Kubernetes
```
