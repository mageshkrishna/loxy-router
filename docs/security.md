# Security

LoxyRouter is made to run on a network you trust. It has simple API keys, but no TLS, user accounts or rate limits.

## Checklist

1. **Set `api_keys`** if anything other than localhost can reach it.
2. **Set `backend_api_key`** (or `api_key` per server) if you set `api_keys`. See the next section.
3. **Put TLS in front**: nginx, Caddy or a cloud load balancer. LoxyRouter speaks plain HTTP.
4. **Don't let clients reach the GPU servers directly.** Otherwise they can go around every rule here.
5. **Keep `/metrics` and `/health` internal.** They never ask for a key, and metrics show server names and addresses.
6. **On Kubernetes, limit who can reach ports 9002 and 8080** with a NetworkPolicy. The gRPC port has no login.

## Two kinds of keys

```mermaid
flowchart LR
    C[Client] -- "api_keys" --> L[LoxyRouter] -- "backend_api_key" --> G[GPU server]
```

| Setting | Protects |
|---|---|
| `api_keys` | LoxyRouter. Clients must send one of them |
| `backend_api_key`, or `api_key` per server | Your GPU servers, for example vLLM started with `--api-key` |

**Without a server key, the client's `Authorization` header is passed on to the GPU server.** That is useful when the
server checks keys itself. But it also means that the server sees the client's LoxyRouter key. With a server key set, the client's is replaced.

Keys in `api_keys` are all equal. There are no users or permissions per key. To change a key, edit the config and restart.

Server keys and `api_keys` can only be set in the config file, so protect that file. The Redis password can come from `LOXY_REDIS_PASSWORD`.

## Headers are not proof

`X-Tenant`, `X-Priority` and `X-Conversation-Id` are taken as the client sends them. Anyone with a key can claim to be
another tenant or mark everything as `interactive`. If that matters, set these headers in the proxy in front and drop the client's own.

## KV transfer fields

vLLM and SGLang accept request fields that say **which host to fetch cache data from** (`kv_transfer_params`,
`bootstrap_host` and similar). From an untrusted client, these could make a GPU server connect to any address.
LoxyRouter removes them, also when nested or written with escape codes. In gateway mode it can't change the body, so it
answers 400. This protection is [unreleased](README.md#versions).

## What is stored and logged

| | |
|---|---|
| Prompts and answers | In memory while a request runs. Never written to disk or logs |
| Prompt hashes, KV index | In memory: numbers, not text |
| Redis | Counts and conversation pins. The conversation ID is part of the key, so treat it as visible |
| Logs | Model, server, timing, conversation ID |

## Container

The image contains only the binary and CA certificates. The Helm chart runs it without root, with a read-only file system
and no extra capabilities. In `kubernetes` discovery mode it may only read EndpointSlices.

## Reporting a problem

Please don't put exploit details in a public issue. Open an issue that says only that you found a security problem, and ask for a private way to send the details.
