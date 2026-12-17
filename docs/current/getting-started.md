# Getting Started

This guide walks you through setting up llm-gateway, starting with a minimal single-provider config and expanding into a production-ready deployment.

## Prerequisites

- At least one backend:
  - A local inference server ([Ollama](https://ollama.com), [vLLM](https://github.com/vllm-project/vllm), [llama-server](https://github.com/ggerganov/llama.cpp), etc.), or
  - An OpenAI or Anthropic API key

## 1. Install

Pre-built binaries for Linux, macOS, and Windows are available on the [Releases](https://github.com/openziti/llm-gateway/releases) page. Download the archive for your platform, extract it, and place the `llm-gateway` binary on your `PATH`.

Or install with Go (requires Go 1.25+):

```bash
go install github.com/openziti/llm-gateway/cmd/llm-gateway@latest
```

Or clone and build locally:

```bash
git clone https://github.com/openziti/llm-gateway.git
cd llm-gateway
go install ./...
```

## 2. Minimal Config: Local Backend

The simplest setup proxies a local inference server. This example uses Ollama, but any server that exposes `/v1/chat/completions` works the same way -- just change the `base_url`. Create `config.yaml`:

```yaml
listen: ":8080"

providers:
  local:
    base_url: "http://localhost:11434"
```

Start the gateway:

```bash
llm-gateway run config.yaml
```

Verify it's running:

```bash
curl http://localhost:8080/health
# {"status":"ok"}
```

See what the gateway knows about its backend -- whether it is healthy, which models it serves, and, once requests flow, how they are doing:

```bash
llm-gateway status
```

With [API keys](#4-securing-the-gateway-with-api-keys) enabled, `status` needs a key at `read-only` or above, passed with `--key` or `LLM_GATEWAY_KEY`. See [Status Surface](status.md#the-status-command).

List available models (these come from your local backend):

```bash
curl http://localhost:8080/v1/models
```

Make a test request:

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
    "model": "llama3",
    "messages": [{"role": "user", "content": "Hello!"}]
  }'
```

At this point you have a working OpenAI-compatible API backed by your local server. Any tool that speaks the OpenAI API (Open WebUI, Continue, etc.) can point at `http://localhost:8080` and use your local models.

Using vLLM or llama-server instead of Ollama? Just change the URL:

```yaml
providers:
  local:                                     # config key name -- works with any backend
    base_url: "http://localhost:8000"        # vLLM default port
```

## 3. Adding Cloud Providers

Extend the config to add OpenAI and/or Anthropic:

```yaml
listen: ":8080"

providers:
  open_ai:
    api_key: "${OPENAI_API_KEY}"

  anthropic:
    api_key: "${ANTHROPIC_API_KEY}"

  local:
    base_url: "http://localhost:11434"
```

API keys are expanded from environment variables at startup. Export them before running:

```bash
export OPENAI_API_KEY="sk-..."
export ANTHROPIC_API_KEY="sk-ant-..."
llm-gateway run config.yaml
```

The gateway routes a model to the local backend that serves it, and otherwise to the hosted provider whose model list holds it:

| Model | Provider |
|---|---|
| served by a local endpoint | Local (configured as `local`) |
| on OpenAI's list | OpenAI |
| on Anthropic's list | Anthropic |

The name's prefix decides nothing, and a name on none of these is refused with a `404`. Each hosted list is fetched from the provider when the gateway starts. See [providers.md](providers.md#model-routing).

All three providers speak the same OpenAI-compatible format -- the Anthropic translation is handled transparently. A client can switch between `gpt-4`, `claude-sonnet-4-20250514`, and `llama3` just by changing the `model` field.

```bash
# hits OpenAI
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model": "gpt-4", "messages": [{"role": "user", "content": "Hello!"}]}'

# hits Anthropic
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model": "claude-sonnet-4-20250514", "messages": [{"role": "user", "content": "Hello!"}]}'
```

Only configured providers are available. If you don't need OpenAI, leave its block out entirely.

See [providers.md](providers.md) for details on request/response translation and error handling.

## 4. Securing the Gateway with API Keys

By default the gateway is open -- any client can make requests. To require authentication, generate a key and add it to the config:

```bash
llm-gateway genkey
# sk-gw-a1b2c3d4e5f6...
```

```yaml
api_keys:
  enabled: true
  keys:
    - name: alice
      key: "sk-gw-a1b2c3d4e5f6..."
```

Clients must now send the key in the `Authorization` header:

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Authorization: Bearer sk-gw-a1b2c3d4e5f6..." \
  -H "Content-Type: application/json" \
  -d '{"model": "llama3", "messages": [{"role": "user", "content": "Hello!"}]}'
```

The `/health` and `/metrics` endpoints remain unauthenticated.

You can restrict keys to specific models using glob patterns:

```yaml
keys:
  - name: alice
    key: "sk-gw-..."
    allowed_models: ["claude-*", "gpt-*"]   # cloud models only

  - name: ci-pipeline
    key: "${CI_GATEWAY_KEY}"
    allowed_models: ["llama3"]              # local models only
```

See [api-keys.md](api-keys.md) for route restrictions and the full authentication flow. Keys that must change without restarting can come from reloadable YAML or HTTP sources; see [key-sources.md](key-sources.md).

## 5. Semantic Routing

Semantic routing lets the gateway choose the best model automatically when a client omits the `model` field (or sends `model: auto`). This is useful when you want different models for different types of requests -- e.g., a coding model for programming questions and a fast local model for general chat.

### Define Routes

Each route maps a name to a backend model:

```yaml
routing:
  default_route: general

  routes:
    - name: coding
      model: claude-sonnet-4-20250514
      description: "code generation, debugging, and technical tasks"
      examples:
        - "write a python function to sort a list"
        - "debug this segfault in my C code"
        - "review this pull request for bugs"

    - name: general
      model: llama3
      description: "general knowledge and conversation"
      examples:
        - "what is the capital of France"
        - "explain how photosynthesis works"
        - "translate hello to Japanese"
```

### Add Heuristic Rules

Heuristics are fast keyword-based rules evaluated before any model calls:

```yaml
routing:
  default_route: general

  heuristics:
    enabled: true
    rules:
      - match:
          keywords: ["code", "debug", "refactor"]
          exclude: ["code fences", "code block"]
        route: coding
      - match:
          has_tools: true
        route: coding

  routes:
    # ... same as above
```

Rules are evaluated in order -- the first match wins. The `exclude` field prevents false positives from boilerplate text (e.g., Open WebUI meta-prompts that mention "code fences").

### Add Embedding-Based Routing

For requests that don't match any heuristic, embedding similarity compares the user's message against the route examples. This requires an embedding model in Ollama:

```bash
ollama pull nomic-embed-text
```

```yaml
routing:
  default_route: general

  heuristics:
    enabled: true
    rules:
      - match:
          keywords: ["code", "debug", "refactor"]
          exclude: ["code fences", "code block"]
        route: coding

  semantic:
    enabled: true
    provider: local
    model: nomic-embed-text
    threshold: 0.75
    ambiguous_threshold: 0.5

  routes:
    # ... same as above
```

### Add the LLM Classifier

For ambiguous cases where embedding similarity falls between the two thresholds, an LLM classifier can act as a tiebreaker:

```yaml
  classifier:
    enabled: true
    provider: local
    model: llama3
    timeout_ms: 5000
    confidence_threshold: 0.7
```

The full cascade is: heuristics -> embeddings -> classifier -> default route. Each layer only runs if the previous one didn't produce a confident result.

Test it by sending a request without a model:

```bash
curl http://localhost:8080/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"messages": [{"role": "user", "content": "write a binary search in Go"}]}'
```

The gateway logs show which layer made the decision and the confidence scores.

See [semantic-routing.md](semantic-routing.md) for threshold tuning, comparison modes, caching, and the full config reference.

## 6. Scaling with Multi-Endpoint Load Balancing

When you have multiple inference backends (Ollama, vLLM, or any OpenAI-compatible server), the gateway keeps a catalog of which backend serves which model, and sends each request only to the backends that serve its model, with weighted rotation and automatic failover among them. Replace `base_url` with an `endpoints` list:

```yaml
providers:
  local:
    endpoints:
      - name: local-gpu
        base_url: "http://localhost:11434"
      - name: remote-gpu
        base_url: "http://10.0.0.2:11434"
        weight: 2
    health_check:
      interval_seconds: 60
      timeout_seconds: 30
```

The `weight` controls traffic proportion among endpoints serving the same model -- the remote GPU above gets ~2x the requests of the local one for a model both serve. Health checks run in the background; if an endpoint goes down, its traffic shifts to the remaining healthy endpoints that serve the same model.

Embedding and classifier requests (when using `provider: local` for semantic routing) select through the same catalog by their configured model.

See [multi-endpoint.md](multi-endpoint.md) for failover behavior and more examples.

## 7. Sharing over Zrok

[zrok](https://zrok.io) lets you expose the gateway -- or reach remote backends -- over an overlay network without opening ports or configuring DNS.

### Exposing the Gateway

Share the gateway so remote clients can reach it:

```yaml
zrok:
  share:
    enabled: true
    mode: private
```

Or via CLI flags:

```bash
llm-gateway run config.yaml --zrok --zrok-mode private
```

The share token is logged at startup. Clients connect using the token rather than an IP address.

### Reaching a Remote Backend

If your inference server runs on a different machine with a zrok share, connect to it without direct network access:

```yaml
providers:
  local:
    zrok_share_token: "remote-ollama-token"
```

This works for any provider and can be mixed with direct HTTP in multi-endpoint configs.

The host machine must have a zrok environment enabled (`zrok2 enable <accountToken>`). See [zrok.md](zrok.md) for persistent shares and more details.

## 8. Metrics and Tracing

### Prometheus Metrics

Enable metrics to track request counts, latency, token usage, routing decisions, and provider errors:

```yaml
metrics:
  enabled: true
```

Scrape `GET /metrics` with Prometheus:

```yaml
# prometheus.yml
scrape_configs:
  - job_name: llm-gateway
    scrape_interval: 15s
    static_configs:
      - targets: ["localhost:8080"]
```

See [metrics.md](metrics.md) for the full list of instruments and example PromQL queries.

### Request Tracing

Enable tracing to log a structured summary of each request, including message roles and truncated content. This is especially useful for debugging semantic routing decisions:

```yaml
tracing:
  enabled: true
  max_content_length: 200
```

Each request is logged with the model, message count, streaming flag, and each message's role and content. Keep this off in production unless you're actively debugging.

## 9. Controlling an Engine from the Gateway

If a GPU is sometimes wanted for something else, run a [harness](harness.md) on its host, beside the engine. The gateway can then start and stop the engine and claim the GPU from wherever you are.

On the inference host, with the engine running as a systemd user unit, write `harness.yaml`:

```yaml
listen: "10.0.0.50:8090"
token: "${HARNESS_TOKEN}"
engines:
  - name: qwen
    gpus: [0]
    systemd:
      units: [qwen-engine.service]
```

```bash
llm-gateway harness run harness.yaml
```

In the gateway's config, name the harness, link the engine to its endpoint, and give yourself a `root` key:

```yaml
harnesses:
  - name: box-5090
    base_url: "http://10.0.0.50:8090"
    token: "${HARNESS_TOKEN}"

providers:
  local:
    endpoints:
      - name: box-5090
        base_url: "http://10.0.0.50:9000"
        models: ["qwen3.8-27b"]
        harness: box-5090
        engine: qwen

api_keys:
  enabled: true
  keys:
    - name: michael
      key: "${OWNER_KEY}"
      level: root
```

`llm-gateway status` now shows the host, its GPU, and its engine. Claim the GPU, and release it when you are done:

```bash
curl -X POST http://localhost:8080/gateway/v1/hosts/box-5090/gpus/0/claim \
  -H "Authorization: Bearer $OWNER_KEY" -d '{"note": "rendering"}'

curl -X POST http://localhost:8080/gateway/v1/hosts/box-5090/gpus/0/release \
  -H "Authorization: Bearer $OWNER_KEY"
```

The claim lets requests in flight finish, stops the engine, and keeps it off until the release. Wait for `llm-gateway status` to show the claim `held` before you use the GPU.

See [harness.md](harness.md) for running the harness as a service and claiming from the machine itself, and [status.md](status.md#control) for every control route.

## 10. Connecting with the Desktop Client

Give the person connecting a [persistent private zrok share](zrok.md#persistent-shares) and a gateway key. Grant their zrok account access if the share belongs to a different account.

On Linux, build and start `llm-gateway-desktop` from the repository root.

```bash
make desktop
./desktop/llm-gateway-desktop daemon
```

Choose **Open Window** from the tray and enter the share token and key. If the machine is new to zrok, the setup page asks for a zrok account token. When the tray reports *connected*, point the assistant at `http://127.0.0.1:8484/v1` and give the assistant its own gateway key. The tray keeps the local door running after the window closes. Build prerequisites, a browser mode, and the Linux launcher and login switches are in the [desktop client guide](desktop-client.md).

## Putting It All Together

A full config combining all of the above:

```yaml
listen: ":8080"

providers:
  open_ai:
    api_key: "${OPENAI_API_KEY}"

  anthropic:
    api_key: "${ANTHROPIC_API_KEY}"

  local:
    endpoints:
      - name: local
        base_url: "http://localhost:11434"
      - name: remote
        zrok_share_token: "gpu-box-token"
        weight: 2
    health_check:
      interval_seconds: 30
      timeout_seconds: 5

api_keys:
  enabled: true
  keys:
    - name: alice
      key: "${ALICE_GATEWAY_KEY}"

routing:
  default_route: general

  heuristics:
    enabled: true
    rules:
      - match:
          keywords: ["code", "debug", "refactor"]
          exclude: ["code fences", "code block"]
        route: coding

  semantic:
    enabled: true
    provider: local
    model: nomic-embed-text
    threshold: 0.75
    ambiguous_threshold: 0.5

  classifier:
    enabled: true
    provider: local
    model: llama3
    timeout_ms: 5000
    confidence_threshold: 0.7

  routes:
    - name: coding
      model: claude-sonnet-4-20250514
      description: "code generation, debugging, and technical tasks"
      examples:
        - "write a python function to sort a list"
        - "debug this segfault in my C code"

    - name: general
      model: llama3
      description: "general knowledge and conversation"
      examples:
        - "what is the capital of France"
        - "explain how photosynthesis works"

metrics:
  enabled: true

tracing:
  enabled: true
  max_content_length: 200
```

## Next Steps

- [configuration.md](configuration.md) -- full config reference and CLI flags
- [providers.md](providers.md) -- provider details, streaming, and error handling
- [semantic-routing.md](semantic-routing.md) -- threshold tuning, comparison modes, and caching
- [api-keys.md](api-keys.md) -- per-key model and route restrictions
- [key-sources.md](key-sources.md) -- reloadable YAML and HTTP key sources
- [multi-endpoint.md](multi-endpoint.md) -- weighted load balancing and failover
- [harness.md](harness.md) -- engines and GPU claims on an inference host
- [status.md](status.md) -- what the gateway reports, and control of its hosts
- [desktop-client.md](desktop-client.md) -- use the hub from a desktop or laptop
- [zrok.md](zrok.md) -- overlay networking for sharing and access
- [metrics.md](metrics.md) -- Prometheus instruments and example queries
