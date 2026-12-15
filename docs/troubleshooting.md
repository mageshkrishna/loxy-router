# Troubleshooting

Start with these two:

```bash
curl -s localhost:8080/status        # add -H "Authorization: Bearer KEY" if api_keys is set
curl -s localhost:8080/metrics | grep -E 'backend_up|route_decisions'
```

## Startup

| Symptom | Cause | Fix |
|---|---|---|
| `auto-discover: no backends found` | No Ollama on localhost ports 11434–11437 | Use `-config`, or set `SCHEDULER_BACKENDS` |
| Same message inside Docker | `localhost` in a container is the container itself | Mount a config with real addresses, or use `--network host` on Linux |
| A setting has no effect | It is misspelled or indented wrongly. Unknown settings are ignored silently | Compare with [Configuration](configuration.md) |
| Kubernetes, Redis or LoRA settings have no effect | You run v0.2.0, which doesn't have them | [Build from source](README.md#versions) |

## `503 no available backend`

Look at `/status` and go down this list:

| What you see | Cause | Fix |
|---|---|---|
| Every server is `down` | Just started (the first check takes a moment), wrong `url`, or firewall | From the same machine: `curl URL/api/version` for Ollama, `curl URL/health` for vLLM |
| Servers are `up`, request is `GET /v1/models` or `/api/tags` | All servers have a `models:` list, and this request names no model | [Model lists](limits.md#model-lists-come-from-one-server) |
| `up`, but always 503 for one model | No server's `models:` contains it | Compare the spelling, including the tag |
| `up`, and 503 only under load | All servers with this model are full, while another server has room | Raise `max_concurrent`, add a server, or retry in the client. [Why](limits.md#queueing-looks-at-all-servers-together) |
| Ollama, `vram_used_pct` is 0.9 or more | Memory guard | Use smaller models, or correct `vram_total_mb` if it is too low |

## Other errors

| Symptom | Cause | Fix |
|---|---|---|
| 401 from LoxyRouter | Missing or wrong key | Send `Authorization: Bearer KEY` |
| 401 from vLLM | vLLM runs with `--api-key` and got the client's key | Set `backend_api_key` |
| 429 | Really overloaded: the queue is full or the wait too long | Respect `Retry-After`, add capacity, or raise `queue` limits |
| 404 "model does not exist", sometimes | Two vLLM servers with different models and no `models:` list | [List the models](limits.md#list-the-models-of-vllm-servers) |
| 400 from LoxyRouter | The body is broken JSON, or contains KV transfer fields in gateway mode | Fix the client |
| 400 or 415 from vLLM | `Content-Type: application/json` is missing | Set it in the client |
| Answer stops with `upstream_stream_interrupted` | The server died or was silent for 5 minutes | Read the server's log. If it was only slow, raise `stream_idle_secs` |
| Fails after exactly 120 s | No headers in time: a slow model load, or a long answer without streaming | Raise `response_header_secs`, or use streaming |

## It works, but not as expected

| Symptom | Cause | Fix |
|---|---|---|
| All traffic goes to one server | All requests start with the same 1 KB, and load is low | Normal, the cache is being used. It spreads when busy. To spread earlier, lower `max_load_skew` or raise `bytes` |
| Only `score`, never `prefix` | Requests have no prompt, `prefix_routing.disabled` is set, or servers are above 90% memory | Check the config and `/status` |
| Ollama keeps reloading models | More models than fit in memory | Fewer models per server, or set `models:` to split them. Set `OLLAMA_KEEP_ALIVE=-1` so that models stay loaded |
| Turns of one chat change servers | No `X-Conversation-Id`, or the pin expired after 10 minutes | Send the header |
| `X-Priority` has no effect | It only matters when all servers are full | Normal |
| `per_token_ms` stays 0 | vLLM answers without streaming show no speed | Normal |
| No tokens until the end | A proxy in front is buffering | nginx: `proxy_buffering off;` |
| `kv_index_blocks` stays 0 | Events are off in vLLM, or the port isn't reachable | Check `--kv-events-config` and the firewall for port 5557 |

## Kubernetes

| Symptom | Cause | Fix |
|---|---|---|
| Router pod isn't ready | Ready means at least one model pod is up | `kubectl get pods -l app=YOUR_LABEL`; check `discovery.podSelector` |
| Router pod restarts or `epp request` never appears | The image is v0.2.0, which has no gateway mode | [Use your own image](kubernetes.md#1-build-an-image) |
| Requests work, but LoxyRouter logs nothing | The gateway can't reach it, and `FailOpen` hides that | Check the Service and port 9002. Use `failureMode=FailClose` while testing |
| `endpointslice discovery unavailable` | No permission to read EndpointSlices. DNS is used instead | Let the chart create its RBAC, or set `discovery.mode=dns` |
| `EPP returned invalid address` in agentgateway | It doesn't accept lists | `endpointPicker.fallbacks=0` |
| Helm: `More than one replica with state.backend=memory` | Replicas need shared state | `state.backend=redis` with `redis.deploy=true` or `state.redis.addr` |
| Some requests fail while model pods are replaced | The pod stops before everyone knows | Use `discovery.mode=kubernetes` and a [`preStop` sleep](kubernetes.md#finding-pods) |

## Asking for help

[Open an issue](https://github.com/mageshkrishna/loxy-router/issues) with the version (first log line), your config **without keys**, the output of `/status`, and the log lines around the problem.
