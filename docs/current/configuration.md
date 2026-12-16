# Configuration

The gateway is configured with a YAML file and optional CLI flags. CLI flags take precedence over the config file.

## Running the Gateway

```bash
llm-gateway run <configPath>
```

| Argument/Flag | Default | Description |
|---|---|---|
| `<configPath>` | (required) | path to the config file |
| `--address` | (from config) | listen address, overrides `listen` in config |
| `--zrok` | `false` | enable zrok sharing, overrides `zrok.share.enabled` |
| `--zrok-mode` | (from config) | zrok share mode (`public` or `private`), overrides `zrok.share.mode` |

CLI flags override config file values. For example, `--address :9090` will override whatever `listen` is set to in the YAML.

## Config File Format

The config loader maps Go struct fields to `snake_case` YAML keys automatically. For example, the struct field `AllowExplicitModel` becomes the YAML key `allow_explicit_model`. The `api_keys` subtree has a stricter contract than the rest of the file: unknown fields and type coercions there are startup errors.

### Environment Variable Substitution

Credential and base-URL fields support environment variable expansion using `${VAR}` syntax:

```yaml
providers:
  open_ai:
    api_key: "${OPENAI_API_KEY}"
  anthropic:
    api_key: "${ANTHROPIC_API_KEY}"

api_keys:
  enabled: true
  sources:
    - type: http
      base_url: "${KEY_API_BASE_URL}"
      token: "${KEY_API_TOKEN}"
```

Variables are expanded once during config loading. This covers provider credentials and URLs, each harness's `token` and `base_url`, Agora's subsystem fields, inline virtual keys, and an HTTP key source's `base_url` and `token`. Key documents read from a file or HTTP response are data and are never expanded.

## Top-Level Keys

```yaml
listen: ":8080"           # HTTP listen address; opt-in/fallback (see note below)

tls:                      # optional: serve the local listener over https
  cert: "/etc/llm-gateway/cert.pem"
  key: "/etc/llm-gateway/key.pem"

zrok:                     # optional: expose the gateway via zrok
  share:
    enabled: false
    mode: private         # public or private (default: private)
    token: ""             # existing persistent share token (private only)
    access_grants: []     # zrok accounts to let in to a share the gateway creates

agora:                    # optional: serve/dial over the Agora overlay
  enabled: false
  serve:
    enabled: false        # serve the gateway over an operator-provisioned tunnel
    tunnel: ""            # bind-target tunnel name (default: instance_name)
  advertisement:
    publish: true         # tri-state; requires serve + workgroup_ids to publish
    workgroup_ids: []
  # see docs/agora.md for the full block (integration_file, api_endpoint, etc.)

harnesses:                # optional: inference hosts whose engines the gateway watches and controls
  - name: box-5090
    base_url: "http://10.0.0.50:8090"
    token: "${BOX_5090_HARNESS_TOKEN}"

providers:                # backend provider configs
  open_ai: ...
  anthropic: ...
  local: ...

metrics:                  # optional: OpenTelemetry metrics
  enabled: false

tracing:                  # optional: request body logging
  enabled: false
  max_content_length: 200 # max characters per message (default: 200)

routing:                  # optional: semantic routing
  ...                     # see docs/semantic-routing.md

api_keys:                 # optional: virtual-key authentication and reloadable sources
  enabled: false
  keys: []                # boot-resident inline keys; each may carry a level
  sources: []             # file and HTTP key sources
  reload:
    max_staleness: 0      # unbounded by default
```

The gateway serves over every enabled transport at once. The local TCP `listen` is **opt-in or fallback**: it starts when `listen` is explicitly set, or as the fallback when no overlay serves (neither `zrok.share.enabled` nor `agora.serve.enabled`). Omit `listen` with an overlay serve enabled to stay private-only -- no plaintext local port is opened.

A zrok share the gateway creates is closed: only the gateway's own zrok account and the accounts listed by email in `access_grants` can access it. A share attached by `token` keeps the grants it was created with, and `access_grants` beside a `token` fails startup. See [Zrok Integration](zrok.md#ephemeral-shares).

`tls` serves the local listener over `https` with the named PEM certificate and key. It applies to that listener only: the zrok and Agora listeners are already encrypted, and both ends identified, by their overlay. `tls` with no local listener opened fails startup, as do a `cert` without a `key` or the reverse, and a file that cannot be read.

An inline key's `level` is `consumer` (the default), `read-only`, or `root`, and decides what it may read and do on the [status surface](status.md); any other value fails startup. Only inline keys carry a level. With `api_keys.enabled: false` the block is inert: levels and restrictions on its keys are ignored, and every caller reads at `read-only`. See [Virtual API Keys](api-keys.md#levels).

See [Virtual API Keys](api-keys.md) for authentication, restrictions, and levels, and [Key Sources](key-sources.md) for the complete source, record, refresh, and staleness contract.

## Provider Configuration

Each provider block is optional. Only configured providers are available for routing. A provider needs at minimum its required credentials (API key for OpenAI/Anthropic) to be initialized.

### OpenAI

```yaml
providers:
  open_ai:
    api_key: "${OPENAI_API_KEY}"      # required
    base_url: "https://api.openai.com" # optional: override for Azure or proxies
    ca_cert: ""                        # optional: PEM authority to trust for base_url
    zrok_share_token: ""               # optional: reach the API through a zrok share
    agora_tunnel: ""                   # optional: reach the API through an Agora tunnel (wins over zrok)
```

If `base_url` is omitted, it defaults to `https://api.openai.com`. Setting `base_url` lets you point at Azure OpenAI, a local proxy, or any OpenAI-compatible API.

### Anthropic

```yaml
providers:
  anthropic:
    api_key: "${ANTHROPIC_API_KEY}"      # required
    base_url: "https://api.anthropic.com" # optional: override base URL
    ca_cert: ""                           # optional: PEM authority to trust for base_url
    zrok_share_token: ""                  # optional: reach the API through a zrok share
    agora_tunnel: ""                      # optional: reach the API through an Agora tunnel (wins over zrok)
```

If `base_url` is omitted, it defaults to `https://api.anthropic.com`.

### Local Backend (Single Endpoint)

Configured under the `local` key. Works with Ollama, vLLM, llama-server, SGLang, or any OpenAI-compatible backend.

```yaml
providers:
  local:
    base_url: "http://localhost:11434"  # optional (default: http://localhost:11434)
    ca_cert: ""                         # optional: PEM authority to trust for base_url
    zrok_share_token: ""                # optional: reach the backend through a zrok share
    agora_tunnel: ""                    # optional: reach the backend through an Agora tunnel (wins over zrok)
    models: ["llama3"]                  # optional: declare the models served; omit to discover them
```

The single form is a catalog of one endpoint, named `local`, probed and health-checked like any endpoint; `health_check` applies to it too.

### Local Backend (Multi-Endpoint)

When `endpoints` is present, it replaces `base_url`, `ca_cert`, `zrok_share_token`, `agora_tunnel`, and `models`, which then belong on each endpoint; any of them left at the top level fails startup. See [docs/multi-endpoint.md](multi-endpoint.md) for details.

```yaml
providers:
  local:
    endpoints:
      - name: gpu-box-1
        base_url: "http://10.0.0.1:11434"
        weight: 3             # optional: receives ~3x traffic (default: 1)
      - name: gpu-box-2
        base_url: "https://10.0.0.2:8443"
        ca_cert: "/etc/llm-gateway/lab-ca.pem" # optional: PEM authority to trust for base_url
      - name: remote
        zrok_share_token: "abc123"
        models: ["qwen3.8-27b"] # optional: declare the models served; omit to discover them
    health_check:
      interval_seconds: 60   # default: 60
      timeout_seconds: 30    # default: 30
```

These fail startup with an error naming the field:

- an endpoint with no `name`, or two endpoints with the same one;
- a `models` list that is present but empty (omit it to discover), or that holds an empty id;
- a top-level `base_url`, `ca_cert`, `agora_tunnel`, `zrok_share_token`, or `models` beside `endpoints` ("move it onto an endpoint").

### Connecting Providers via Zrok

Any provider can be reached through a zrok share instead of (or alongside) a direct URL. Set `zrok_share_token` on the provider config. The gateway creates a zrok access object that provides an HTTP client routing through the zrok overlay network. See [docs/zrok.md](zrok.md) for details.

### Connecting Providers via Agora

Any provider can also be reached over an Agora tunnel by setting `agora_tunnel`. This requires `agora.enabled: true`. The gateway attaches each unique tunnel once at startup and hands the provider a shared HTTP client that dials the tunnel. The `base_url` passes through unchanged, so a cloud-egress provider keeps its real `https://` URL and TLS rides the tunnel end-to-end. When both `agora_tunnel` and `zrok_share_token` are set on the same provider, **Agora wins**. See [docs/agora.md](agora.md) for the full block, serving, and the three scenarios.

### Trusting a Certificate Authority

An `https` `base_url` works out of the box when its certificate chains to an authority the system already trusts. For a lab's own certificates, `ca_cert` names a PEM file holding the authority to trust instead. It replaces the system's roots for that URL, as `curl --cacert` does, and covers everything the gateway sends there: completions, health probes, and model lists.

`ca_cert` is accepted beside every `base_url`: `providers.open_ai`, `providers.anthropic`, `providers.local`, each `providers.local.endpoints[]`, and each [HTTP key source](key-sources.md#http-source-fields). Semantic routing's OpenAI calls use the OpenAI provider's client, so they trust the same authority.

These fail startup with an error naming the field:

- `ca_cert` beside `zrok_share_token` or `agora_tunnel` on the same site, since the overlay identifies the far end and the authority would never be consulted;
- `ca_cert` where the `base_url` is not `https`, including an omitted one: the local provider defaults to `http://localhost:11434`;
- `ca_cert` on `providers.open_ai` or `providers.anthropic` with no `api_key`, since the provider is never built;
- a `ca_cert` file that cannot be read or holds no PEM certificate.

## Inference Hosts

```yaml
harnesses:
  - name: box-5090
    base_url: "https://10.0.0.50:8090"
    ca_cert: "/etc/llm-gateway/lab-ca.pem" # optional: PEM authority to trust for base_url
    token: "${BOX_5090_HARNESS_TOKEN}"
  - name: box-3090
    zrok_share_token: "def456"
    token: "${BOX_3090_HARNESS_TOKEN}"

providers:
  local:
    endpoints:
      - name: box-5090
        base_url: "http://10.0.0.50:9000"
        models: ["qwen3.8-27b"]
        harness: box-5090
        engine: qwen
```

Each entry under `harnesses` is a [harness](harness.md) running on an inference host. The gateway dials it at a `base_url` or over a `zrok_share_token`, never both, with the `token` from that harness's own config. Over a plain `http` URL the token travels in the clear.

`harness` and `engine` on an endpoint name the engine behind it, as the harness's config names it. They go together, and only an entry in `endpoints` takes them. With the link, the gateway knows whether the engine is stopped, claimed, loading, or failed, and [takes the endpoint out of rotation](multi-endpoint.md#out-of-rotation) accordingly. A linked endpoint has to declare its `models`, because the gateway must know what a stopped engine would serve even if it has never seen it run. An engine with no endpoint needs nothing here: the gateway shows every engine its harness reports on the [status surface](status.md#hosts).

A harness that is down does not stop the gateway from starting, or hold it up. An `engine` its harness does not know can't be caught at startup for the same reason. It is logged once when the harness first answers without it, and shown as `unknown`.

These fail startup with an error naming the field:

- a harness with no `name`, or two with the same one;
- a harness with no `token`, or one that ends in whitespace or contains a control character, which no request could carry;
- a harness with both `base_url` and `zrok_share_token`, or neither;
- a `ca_cert` on a harness that breaks the rules [above](#trusting-a-certificate-authority);
- an endpoint with only one of `harness` and `engine`, one naming a harness that is not declared, or a linked one with no `models`;
- a public zrok share with any harness configured. That includes a share attached by `zrok.share.token`: the gateway asks zrok for its mode, and refuses to start if it is not private or the mode can't be read.

## Metrics Configuration

```yaml
metrics:
  enabled: true       # enable OpenTelemetry metrics with Prometheus exporter
```

When enabled, the Prometheus metrics endpoint is served at `GET /metrics` on the main listener. See [docs/metrics.md](metrics.md) for the full list of instruments.

## Tracing Configuration

```yaml
tracing:
  enabled: true             # enable request body logging
  max_content_length: 200   # max characters per message in log output (default: 200)
```

When enabled, each chat completion request is logged with a structured summary showing the requested model, message count, streaming flag, tool count, and each message's role and truncated content. Newlines in message content are escaped to keep each log entry on a single line.

This is useful for debugging semantic routing decisions -- it shows exactly what the client sent, making it easy to identify why a heuristic rule matched or why a request was routed unexpectedly.

## Startup Sequence

1. Load the YAML file; strictly bind and validate `api_keys`; resolve environment references and normalize defaults.
2. Apply CLI flag overrides.
3. Initialize Agora, attach every provider and key-source dial tunnel, and prepare serving when enabled.
4. Initialize providers, run the first probe of every local endpoint to fill the catalog, start polling each harness, and build the router.
5. Initialize OpenTelemetry metrics when enabled.
6. Boot-load inline, file, and HTTP key contributions; publish one composed snapshot; start source refresh loops.
7. Initialize the semantic router when configured.
8. Start the HTTP server over every enabled transport (local, zrok share, and/or Agora tunnel); the local listener serves `https` when `tls` is set.
9. Dispatch `SIGHUP` to reloadable key sources on Unix; wait for SIGINT or SIGTERM to shut down.

On shutdown, HTTP servers drain first. The key store then cancels and joins every refresh before the gateway closes providers, its zrok share, zrok access objects, and the Agora subsystem. That ordering ensures a key-source request finishes using its borrowed overlay transport before the transport owner is closed. Ephemeral zrok shares are deleted; supplied persistent shares are only disconnected.

## Full Example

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
        zrok_share_token: "abc123"

metrics:
  enabled: true

api_keys:
  enabled: true
  keys:
    - name: breakglass
      key: "${BREAKGLASS_KEY}"
  sources:
    - type: file
      name: managed
      path: "/etc/llm-gateway/keys.yaml"
      watch: true
      poll_interval: "30s"
  reload:
    max_staleness: "10m"

tracing:
  enabled: true
  max_content_length: 300

routing:
  default_route: general

  heuristics:
    enabled: true
    rules:
      - match:
          keywords: ["translate"]
        route: general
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
    - name: coding
      model: claude-haiku-4-5-20251001
      description: "code generation and debugging"
      examples:
        - "write a python function to sort a list"
    - name: general
      model: qwen3-vl:30b
      description: "general knowledge and conversation"
      examples:
        - "what is the capital of France"
```
