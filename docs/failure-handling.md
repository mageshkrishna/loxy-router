# Failure handling

GPU servers fail in more ways than "down". This page lists each case, what LoxyRouter does, and why. It describes the
**proxy**. Behind a Kubernetes gateway, the gateway handles retries ([see below](#behind-a-kubernetes-gateway)).

Retrying on another server when one fails before answering is in v0.2.0. The rest of this page is [unreleased](README.md#versions).

## Summary

| What happens | What LoxyRouter does | Counts against the server? |
|---|---|---|
| Connection refused, or no connection within 5 s | Tries the next server. Marks this one down until a health check passes | yes |
| Accepts, but sends no headers for 120 s | Tries the next server | yes |
| Closes the connection before answering | Tries the next server | yes |
| Had already closed an idle connection | Tries again on a fresh connection, up to 2 times | no |
| Dies in the middle of an answer | Reports an error and drops the client connection. No retry | yes |
| Silent for 300 s in the middle of an answer | Same | yes |
| Answers with 4xx or 5xx | Passes the answer on. No retry | no |
| The client leaves | Stops the request on the server and frees the slot | no |
| No server left to try | 503 | – |

## A cut-off answer must look cut off

Suppose a GPU crashes halfway through a sentence. HTTP ends a stream with a special marker meaning "complete". If a proxy
just stops, the Go HTTP library adds that marker by itself, and the client shows half an answer as if it were whole.

LoxyRouter does two things instead:

1. **It sends an error inside the stream**, in the format the client expects:

   | Request | Error sent |
   |---|---|
   | OpenAI stream | `data: {"error":{"message":"backend connection lost during streaming response","type":"api_error","code":"upstream_stream_interrupted"}}` |
   | Anthropic stream (`/v1/messages`) | an `event: error` |
   | Ollama stream | `{"error":"backend connection lost during streaming response"}` |
   | Not a stream | nothing, since it would break the JSON |

2. **It drops the connection without the marker.** The client's HTTP library reports an incomplete response. With `curl` this is exit code 18.

Why not retry? The client already has part of the answer. A second server would write a *different* answer, and the two halves wouldn't fit together.

**In your app:** treat a stream that ends without `data: [DONE]` as failed.

## Circuit breaker

Some servers accept connections and pass health checks but never answer. Without protection, every request sent there would wait the full 120 s first.

```mermaid
stateDiagram-v2
    [*] --> Normal
    Normal --> Resting: 3 failures in a row
    Resting --> Testing: after 15 s
    Testing --> Normal: the test request works
    Testing --> Resting: it fails
```

- While resting, a server gets no requests and its slots don't count as capacity.
- After 15 s, **one** request tests it. The others keep using healthy servers.
- Any success resets the count. Only failures in a row matter.
- A client pressing "stop" never counts.
- Results from requests that began before the rest are ignored, because they say nothing about the server now.
- **If every server for a model is resting, they are used anyway.** Trying is better than refusing for sure.

See it in `scheduler_backend_tripped`.

## Stale connections

LoxyRouter keeps connections open to save time. A server may close one just as a request is being sent on it. That isn't a
fault of the server, so the request is sent again on a new connection. Without this, a healthy server would sometimes produce a 503.

The server can very rarely have started the request before closing. Generating text twice does no harm, but a request with side effects could run twice.

## Timeouts

| Limit | Default | Setting |
|---|---|---|
| Connect | 5 s | fixed |
| Wait for response headers | 120 s | `timeouts.response_header_secs` |
| Silence inside a response | 300 s | `timeouts.stream_idle_secs` |
| Time in the queue | 300 s | `queue.max_wait_secs` |
| Finish running requests at shutdown | 30 s | `timeouts.shutdown_secs` |

There is **no limit on total length**. An answer may run for an hour as long as tokens keep coming.

- `response_header_secs` must be longer than your slowest model load. Non-streaming requests send headers only when the whole answer is done, so raise it if you have long ones.
- vLLM often sends headers early, so the wait for the *first token* counts as silence. If your servers queue for more than 5 minutes, raise `stream_idle_secs`.

## Overload

When every server is full, requests wait. They are turned away with **429** and a `Retry-After` header when the queue for
their priority is full, or when they have waited `max_wait_secs`. `Retry-After` is an estimate (queue length × recent pace), from 1 to 60 seconds.

**429 means "working but busy, come back later". 503 means "no server can take this".** The queue watches total
capacity, so there is one surprise: [a full model can give a 503](limits.md#queueing-looks-at-all-servers-together).

## Shutdown

On SIGTERM, LoxyRouter stops accepting requests, finishes the running ones for up to `shutdown_secs`, and exits. A second signal exits at once.
In Kubernetes, `terminationGracePeriodSeconds` must be larger than `shutdown_secs` (the chart uses 40 and 30).

## When parts around it fail

| Fails | Effect |
|---|---|
| Redis | Each replica uses its own counts and logs a warning. Traffic continues |
| Redis at startup | Waits up to 30 s (`state.startup_wait_secs`), then exits |
| A LoxyRouter replica | Its slots are freed after 5 s without a heartbeat |
| DNS or the Kubernetes API | The last known list of pods is kept |
| A server's `/metrics` or `/api/ps` | The last known values are used, with a warning in the log |
| KV events | Prompt routing goes back to the hash |

## Behind a Kubernetes gateway

The gateway sends the request, so it decides about retries and broken answers. LoxyRouter still drops pods that fail
health checks. With `endpoint_picker.fallbacks`, it also names the next-best pods for gateways that can retry. When the gateway reports that it used one, LoxyRouter marks the first pod down.

With the default `failureMode: FailOpen`, the gateway picks a pod by itself if LoxyRouter is unreachable.
