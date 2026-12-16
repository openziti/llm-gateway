# Local Endpoints and the Catalog

When you have several inference backends (e.g., GPU machines running Ollama, vLLM, llama-server, or any OpenAI-compatible server), the gateway keeps a **catalog** of which endpoint serves which model. A request for a model goes only to the endpoints that serve it, with weighted rotation, health checking, and automatic failover among them.

## Backend Compatibility

The gateway sends chat completions to `POST {base_url}/v1/chat/completions` -- the standard OpenAI-compatible endpoint. Any backend that implements this endpoint works as a local endpoint:

- [Ollama](https://ollama.com)
- [llama.cpp / llama-server](https://github.com/ggerganov/llama.cpp)
- [vLLM](https://github.com/vllm-project/vllm)
- [SGLang](https://github.com/sgl-project/sglang)
- Any other OpenAI-compatible inference server

The `local` config key is the section name -- it does not restrict which backends you can use.

## Configuration

Replace the single `base_url`/`zrok_share_token` with an `endpoints` list:

```yaml
providers:
  local:
    endpoints:
      - name: gpu-box-1
        base_url: "http://10.0.0.1:11434"
        weight: 3
      - name: gpu-box-2
        base_url: "http://10.0.0.2:11434"
        models: ["qwen3.8-27b"]
      - name: remote
        zrok_share_token: "abc123"
      - name: gpu-box-3
        agora_tunnel: "infer-3"
    health_check:
      interval_seconds: 60
      timeout_seconds: 30
```

Each endpoint has a `name`, required and unique, used in logs and metrics, and one transport: a `base_url` for direct HTTP, a `zrok_share_token` for a zrok share, or an `agora_tunnel` for an Agora tunnel. You can mix all three in the same config. When an endpoint sets both `agora_tunnel` and `zrok_share_token`, Agora wins. See [docs/agora.md](agora.md) for Agora setup.

The optional `weight` field (default: 1) controls the proportion of a model's traffic each endpoint serving it receives. An endpoint with `weight: 3` gets roughly 3x the requests of an endpoint with `weight: 1` for a model both serve.

The single `base_url` form is the same thing with one endpoint: a pool of one, named `local`, probed and health-checked like any other. It takes `models` too.

### Health Check Settings

| Key | Default | Description |
|---|---|---|
| `interval_seconds` | 60 | seconds between health check rounds |
| `timeout_seconds` | 30 | per-endpoint timeout for the health check request |

## Which Models an Endpoint Serves

By default an endpoint's models are **discovered**: the model list its health probe fetches is kept. An endpoint's models stay in the catalog while it is unhealthy -- the last list the probe saw, held in memory, corrected by the next successful probe. An endpoint that has been down since the gateway started has none.

Where an endpoint's own listing can't be trusted -- an engine that answers to a name it doesn't list -- **declare** its models instead:

```yaml
      - name: box-5090
        base_url: "http://10.0.0.50:9000"
        models: ["qwen3.8-27b"]
```

A declaration replaces discovery for that endpoint rather than adding to it, so the answer to "why did this request go there" is always readable from one place. A declared model stays in the catalog whether or not its endpoint is up. When a declared endpoint's own listing disagrees with its declaration, the gateway logs a warning naming both lists and keeps to the declaration; the warning is logged when the disagreement changes, not on every probe. An endpoint that has not answered since boot has nothing to disagree with.

Model ids match exactly. `Qwen3.8-27b` and `qwen3.8-27b` are different models.

## How It Works

### Pools

The endpoints serving a model form that model's **pool**. A request goes to the pool for its model, and nowhere else. Inside a pool, requests rotate across healthy members by weight: each member appears in the rotation proportionally to its weight, and each request advances the pool's counter to the next healthy member.

If no member of a pool is healthy, the gateway still makes one attempt at the pool's first member before refusing. Health marks can lag recovery under probe backoff, and a pool of one is a common case.

A model no endpoint serves is not sent to a local endpoint at all. See [Model Routing](providers.md#model-routing).

### Out of Rotation

An endpoint [linked to an engine](configuration.md#inference-hosts) is taken out of rotation while the gateway knows that the engine is stopped, failed, or claimed, or is draining because its GPU has just been claimed or it is [being stopped](status.md#control). It is sent nothing, whatever its health says, including the best-effort attempt above. Requests already in flight on it are left to finish. It goes back in when its engine is running and its GPU is free.

A held claim keeps the endpoints on its GPU out even when an engine there is running, because a person started it by hand or it would not stop. The gateway sends it nothing and leaves the rest to the person at the machine.

When every member of a pool is out, the gateway answers `503 service_unavailable` at once, with no attempt, and says why:

```json
{"error": {"message": "model 'qwen3.8-27b' is unavailable: its GPU is claimed since 2026-12-15T09:30:00Z", "type": "service_unavailable"}}
```

Otherwise the reason is that its engine is stopped, is stopping, or has failed. A claim wins over the others, and the earliest is given if there are several. The answer names no endpoint and no person. When some members are out and the rest are unhealthy, the best-effort attempt goes to the first that is not out.

Being out is not a health change and does not change the probes. If the engine's harness can't be reached, the endpoint goes back in and is judged by its health alone.

### Health Checking

Each endpoint is probed by asking it for its model list: `GET /v1/models` first (the standard OpenAI-compatible endpoint), falling back to `GET /api/tags` (Ollama's native endpoint). An endpoint is **healthy** when either returns a model list the gateway can read, and that list becomes the endpoint's listing. It is **unhealthy** when neither does: the request fails (connection refused, timeout, DNS error), returns a non-200 status, or returns a body that isn't a model list.

The first probe of every endpoint runs at startup, concurrently, before any listener opens, so a discovered model routes on the first request. An endpoint that drops packets rather than refusing holds startup for one probe timeout. Later probes run in the background every interval.

Failing endpoints are rechecked with exponential backoff -- each consecutive failure increases the delay by one interval, up to 10x the base interval. This avoids hammering infrastructure that is down or rate-limiting. The backoff resets when the endpoint recovers.

While an engine linked to an endpoint is loading, the endpoint is probed every few seconds whatever backoff it had earned, so it joins its pool soon after the engine first answers. Health does not carry over from one run of an engine to the next: when a harness reports a start more recent than the endpoint's last successful probe, the endpoint is marked unhealthy and probed again before it is sent anything.

Health state transitions are logged:

```
endpoint 'gpu-box-1' is now unhealthy
endpoint 'gpu-box-1' is now healthy
```

The probe that finds a healthy endpoint down also logs why, as an error. While the endpoint stays unhealthy, further failures are logged at debug level.

If the system detects a long gap since the last health check (e.g., after a VM sleep/wake cycle), endpoint checks are staggered to avoid flooding the network with simultaneous reconnection attempts.

### Failover

When a chat completion or streaming request fails with a **network error** (connection refused, timeout, DNS failure, a dropped connection), the member is marked unhealthy and the request moves to the next healthy member of the same pool. Each member is tried at most once.

**Application-level errors** (HTTP 400, 404, model not found, etc.) are **not** retried. These indicate a problem with the request itself, not the endpoint, so failing over would just repeat the same error. A cancelled or timed-out request is not retried either, and marks nothing unhealthy.

If every attempt fails with a network error, the gateway answers `503 service_unavailable` itself, naming the model and the reason and no endpoint:

```json
{"error": {"message": "model 'qwen3.8-27b' is unavailable: no endpoint serving it could be reached", "type": "service_unavailable"}}
```

This is a refusal, not a completion: like every request rejected before dispatch, it writes no usage record.

### Model Listing

`GET /v1/models` is answered from the catalog: every local model it holds, whether or not an endpoint serving it is up right now, then the hosted providers' lists. A local model shadows a hosted one of the same name. No local endpoint is queried per request.

A model whose endpoint is down stays on the list, and a request for it gets the `503` above, which can say why. A list cannot, and many assistants read it only once at startup.

## Selection for Semantic Routing

When semantic routing is configured with `provider: local`, the embedding and classifier calls select through the catalog by the model each is configured with: an embedding request goes only to an endpoint serving the embedding model, with the same pool failover as chat completions.

The catalog's HTTP client works as a custom `http.RoundTripper` that:
1. Selects the next healthy member of the configured model's pool
2. Rewrites the request URL to target that member
3. Uses the member's own HTTP transport (supporting zrok- and Agora-based endpoints)
4. On network errors, marks the member unhealthy and retries with the next one

The embedding and classifier models must be in the catalog. Since the first probe runs before semantic routing starts, a discovered model is there in time; a model no endpoint serves fails exemplar embedding at startup, as an unreachable embedding backend does.

## Example: Two Engines, One Model

```yaml
providers:
  local:
    endpoints:
      - name: box-3090
        base_url: "http://10.0.0.30:8000"
      - name: box-5090
        base_url: "http://10.0.0.50:9000"
        weight: 3
        models: ["qwen3.8-27b"]
      - name: box-2080ti
        base_url: "http://10.0.0.20:11434"
```

If the 3090 lists `qwen3.8-27b`, requests for it rotate between the 3090 and the 5090, roughly one to three, and never reach the 2080ti. If the 5090's engine stops and the endpoint is not linked to a [harness](configuration.md#inference-hosts), a request in flight to it fails over to the 3090, and the next probe marks the 5090 unhealthy until it is back.

## Example: Mixed Backends

The endpoints don't all have to run the same software:

```yaml
providers:
  local:
    endpoints:
      - name: ollama-box
        base_url: "http://10.0.0.1:11434"
      - name: vllm-server
        base_url: "http://10.0.0.2:8000"
        weight: 2
      - name: llama-server
        base_url: "http://10.0.0.3:8080"
```

The gateway sends `POST /v1/chat/completions` to each endpoint regardless of what software is behind the URL.
