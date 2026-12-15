# Integrations

Any tool that works with Ollama or an OpenAI-compatible server works with LoxyRouter: change its base URL.

| Your tool speaks | Base URL |
|---|---|
| OpenAI | `http://localhost:8080/v1` |
| Ollama | `http://localhost:8080` (Ollama servers only, vLLM has no `/api`) |

**If the tool shows a model list,** read [how model lists work](docs/limits.md#model-lists-come-from-one-server) first. With a `models:` list on every server, the menu stays empty and you enter the name by hand.

**If you set `api_keys`,** put the key where the tool asks for an API key.

These examples follow each tool's usual settings. Only `curl` and plain HTTP clients are part of our tests.

## Install

**Binary (no Go required):**
```bash
# Linux
curl -L https://github.com/mageshkrishna/loxy-router/releases/latest/download/loxy-router-linux-amd64 \
  -o loxy-router && chmod +x loxy-router

# Mac (Apple Silicon)
curl -L https://github.com/mageshkrishna/loxy-router/releases/latest/download/loxy-router-darwin-arm64 \
  -o loxy-router && chmod +x loxy-router
```

**Docker** (the image is for amd64):
```bash
docker run -p 8080:8080 -v "$PWD/config.yaml:/config.yaml:ro" \
  ghcr.io/mageshkrishna/loxy-router:latest -config /config.yaml
```
Inside a container, `localhost` is the container itself. Use real addresses in `config.yaml`.

**With Go:**
```bash
go install github.com/mageshkrishna/loxy-router@latest
```

These give you v0.2.0. For newer features, [build from source](docs/README.md#versions).

---

## Zero-Config Start

If Ollama is running locally on the default port, no config needed:
```bash
./loxy-router
# auto-discover: found Ollama at http://localhost:11434
# loxy-router listening on :8080
```

Multiple Ollama instances via environment variable:
```bash
SCHEDULER_BACKENDS=http://localhost:11434,http://localhost:11435 ./loxy-router
```

---

## Open WebUI

```bash
docker run -d -p 3000:8080 \
  --add-host=host.docker.internal:host-gateway \
  -e OLLAMA_BASE_URL=http://host.docker.internal:8080 \
  ghcr.io/open-webui/open-webui:main
```

Open WebUI runs in a container, so `localhost` wouldn't reach LoxyRouter on your machine.

The model menu comes from `/api/tags`. For it to work, don't set `models:` on your servers, and have the same models on all
of them. For vLLM servers, add an OpenAI connection with the URL `http://host.docker.internal:8080/v1` in the settings instead.

---

## Continue (VS Code, JetBrains)

In `~/.continue/config.yaml`:

```yaml
name: local
version: 1.0.0
schema: v1
models:
  - name: Llama 3 (LoxyRouter)
    provider: ollama
    model: llama3
    apiBase: http://localhost:8080
```

For vLLM, use `provider: openai` and `apiBase: http://localhost:8080/v1`.

---

## Python (openai SDK)

```python
from openai import OpenAI

client = OpenAI(
    base_url="http://localhost:8080/v1",
    api_key="not-needed",  # required by the SDK; ignored by LoxyRouter unless api_keys is set
)

response = client.chat.completions.create(
    model="llama3",
    messages=[{"role": "user", "content": "hello"}],
)
print(response.choices[0].message.content)
```

Streaming:
```python
stream = client.chat.completions.create(
    model="llama3",
    messages=[{"role": "user", "content": "count to 10"}],
    stream=True,
)
for chunk in stream:
    print(chunk.choices[0].delta.content or "", end="", flush=True)
```

---

## JavaScript / TypeScript (openai SDK)

```typescript
import OpenAI from "openai";

const client = new OpenAI({
  baseURL: "http://localhost:8080/v1",
  apiKey: "not-needed",
});

const response = await client.chat.completions.create({
  model: "llama3",
  messages: [{ role: "user", content: "hello" }],
});
console.log(response.choices[0].message.content);
```

---

## LiteLLM

LiteLLM handles keys, budgets and cloud models. LoxyRouter chooses the GPU. In LiteLLM's config:

```yaml
# litellm_config.yaml
model_list:
  - model_name: llama3
    litellm_params:
      model: ollama/llama3
      api_base: http://localhost:8080
  - model_name: qwen3-32b            # on vLLM
    litellm_params:
      model: openai/qwen3-32b
      api_base: http://localhost:8080/v1
      api_key: your-loxyrouter-key   # any text if api_keys isn't set
```

---

## LangChain (Python)

```python
from langchain_openai import ChatOpenAI

llm = ChatOpenAI(
    base_url="http://localhost:8080/v1",
    api_key="not-needed",
    model="llama3",
)
response = llm.invoke("hello")
```

---

## curl

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
    "model": "llama3",
    "messages": [{"role": "user", "content": "hello"}],
    "stream": false
  }'
```

> vLLM needs `Content-Type: application/json`, and LoxyRouter doesn't add it. Ollama accepts requests without it.

---

## Optional headers

| Header | Effect |
|---|---|
| `X-Priority: interactive` (default), `batch`, `background` | Order in the queue when all servers are full. Running requests aren't interrupted |
| `X-Conversation-Id: <id>` | Every turn goes to the same server |
| `X-Tenant: <name>` ([unreleased](docs/README.md#versions)) | Teams share capacity fairly |

Python example:
```python
response = client.chat.completions.create(
    model="llama3",
    messages=[{"role": "user", "content": "hello"}],
    extra_headers={
        "X-Priority": "batch",
        "X-Conversation-Id": "my-session-123",
    },
)
```

---

## Kubernetes

For the gateway mode, discovery, the Helm chart and several replicas, see the [Kubernetes guide](docs/kubernetes.md).

The smallest setup works with v0.2.0: one replica and a fixed list of servers.

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: loxy-router
spec:
  replicas: 1          # more than one needs Redis
  selector:
    matchLabels: {app: loxy-router}
  template:
    metadata:
      labels: {app: loxy-router}
    spec:
      terminationGracePeriodSeconds: 40   # longer than timeouts.shutdown_secs
      containers:
        - name: loxy-router
          image: ghcr.io/mageshkrishna/loxy-router:v0.2.0
          ports:
            - containerPort: 8080
          env:
            - name: SCHEDULER_BACKENDS     # Ollama servers
              value: "http://ollama-1:11434,http://ollama-2:11434"
---
apiVersion: v1
kind: Service
metadata:
  name: loxy-router
spec:
  selector: {app: loxy-router}
  ports:
    - port: 8080
```

Each address must lead to **one** Ollama pod. A normal Service in front of several pods hides which pod has the model.

---

## Custom Routing Plugin

`SchedulerPlugin` is a Go interface with one method. It isn't loaded at runtime: you add a file to the source and build
your own binary. Returning `("", nil)` leaves the choice to the normal rules.

```go
package main

import "strings"

// CostRouter sends large models to a dedicated high-VRAM backend.
type CostRouter struct{}

func (c *CostRouter) Pick(model string, backends []*Backend) (string, error) {
    if strings.HasSuffix(model, ":70b") || strings.HasSuffix(model, ":72b") {
        return "high-vram-node", nil // name must match config.yaml
    }
    return "", nil // fall through to the built-in scheduler
}
```

Register it as the last argument of `NewScheduler` in `main.go`:
```go
sched := NewScheduler(pool, store, conv, &CostRouter{})
```

---

## Prometheus and Grafana

Let Prometheus read `http://localhost:8080/metrics`, then use Prometheus as the data source in Grafana. Metrics, queries and alerts: [Monitoring](docs/monitoring.md).
