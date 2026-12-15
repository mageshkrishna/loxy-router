# End-to-end test (kind + agentgateway, no GPU)

Checks gateway mode on a real Kubernetes cluster on your machine. The model pods
are simulated, so it tests routing and failures, not speed. How the setup works:
[Kubernetes guide](../../docs/kubernetes.md).

```
client ──► agentgateway ──"which pod?"──► LoxyRouter (endpoint picker, installed with the Helm chart)
                └──────────────────────────► 3 × llm-d-inference-sim (fake vLLM with real /metrics)
```

```bash
test/e2e/run.sh          # 1 replica, in-memory state
test/e2e/run.sh redis    # 3 replicas sharing state through Redis
```

Needs docker, kind, kubectl, helm, go and python3. The cluster is left running
so you can poke at it; `kind delete cluster --name loxy-e2e` removes it.

## Scenarios (`scenarios.py`)

Each sends real HTTP requests through the gateway, then checks LoxyRouter's own
`epp request` log lines to see which pod it picked.

| Scenario | Checks |
|---|---|
| `prefix` | 6 agents × 8 requests: each agent's prompt always lands on the same pod; agents spread over pods |
| `spread` | 60 concurrent unique prompts use all 3 pods, all 200 |
| `conversation` | 6 turns with different prompts and one `X-Conversation-Id` stay on one pod |
| `failure` | kill the pod that **owns** the traffic's prompt while sending 5 req/s: zero failed requests |
| `replicas` | 3 LoxyRouter replicas send the same prompt to the same pod |
| `router` | kill a LoxyRouter replica mid-traffic: zero failed requests |
| `redis` | Redis off for 15 s mid-traffic: zero failed requests (local-count fallback) |

## What testing found (and fixed)

| Finding | Fix |
|---|---|
| With DNS discovery, killing the busy pod failed 1–12 requests: the gateway drops a terminating pod instantly (it watches the API), DNS polling lags by up to one interval | `discovery.mode: kubernetes` watches EndpointSlices; 0 failures over 13 kills since |
| agentgateway v1.8.1 rejects a comma-separated endpoint list (`EPP returned invalid address`) | Fallback endpoints are opt-in (`endpoint_picker.fallbacks`, default 0) |
| Fresh install with Redis: LoxyRouter started first, exited, crash-looped until Redis was up | Waits for Redis with backoff (`state.startup_wait_secs`, default 30) |
| Chart: the bundled Redis pod matched the router Service selector, so some gateway calls hit Redis and, with `FailOpen`, silently bypassed LoxyRouter | Router pods get `app.kubernetes.io/component: router`; every selector now matches one workload |
| The first "pod failure" test killed a random pod, often an idle one, and passed without proving anything | It now kills the pod that owns the traffic's prompt |
