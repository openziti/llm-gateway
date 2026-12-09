# Providers

The gateway presents a single OpenAI-compatible API to clients and translates requests to the appropriate backend provider. Three provider types are supported: OpenAI (and compatible APIs), Anthropic, and a local/self-hosted provider for any backend that implements `/v1/chat/completions`.

## API Surface

All clients interact with the gateway using the OpenAI chat completions format:

```
POST /v1/chat/completions    chat completions (streaming and non-streaming)
GET  /v1/models              list available models from all providers
GET  /health                 health check
GET  /metrics                Prometheus metrics (when enabled)
```

Requests and responses follow the [OpenAI API format](https://platform.openai.com/docs/api-reference/chat). By default, the gateway does not require an API key from clients -- authentication is between the gateway and the upstream providers. Optionally, the gateway can enforce its own [virtual API keys](api-keys.md) for client authentication.

## Model Routing

The gateway decides where a model lives, in a fixed order, after semantic routing and capability aliases have resolved the model and after the key's permission check:

1. If a local endpoint serves the model -- the [catalog](multi-endpoint.md) holds it -- the request goes to that model's pool of local endpoints.
2. Otherwise, a name with a hosted provider's prefix goes to that provider:

   | Prefix | Provider | |---|---| | `gpt-*`, `o1-*`, `o3-*` | OpenAI | | `claude-*` | Anthropic |

   Prefix matching is case-insensitive. 3. Otherwise the gateway refuses the request itself.

**A locally served model wins, whatever it is called.** A local `gpt-oss:20b` is served by the local endpoint that has it, whether or not OpenAI is configured. Catalog ids match exactly.

**A name nobody serves is refused at the gateway, and no backend is touched.** A request for a model no local endpoint serves and no hosted prefix claims gets a `404`:

```json
{"error": {"message": "model 'qwen3.8-27' not found", "type": "not_found_error"}}
```

A backend that answers to model names it doesn't list -- a server that ignores the `model` field is the common case -- needs a [`models` declaration](multi-endpoint.md#which-models-an-endpoint-serves) for the names it should receive.

A model the catalog holds whose endpoints all fail to answer gets a `503 service_unavailable` from the gateway; see [failover](multi-endpoint.md#failover). If the provider a prefix names isn't configured, the gateway returns an error:

```json
{"error": {"message": "provider 'openai' is not configured", "type": "invalid_request_error"}}
```

None of these refusals writes a usage record.

## OpenAI Provider

The OpenAI provider is a direct pass-through. Requests are forwarded to `POST {base_url}/v1/chat/completions` with an `Authorization: Bearer` header. Responses are returned unmodified.

This means any OpenAI-compatible API can be used as the OpenAI provider by setting `base_url` -- for example, Azure OpenAI or a local vLLM server.

Model listing calls `GET {base_url}/v1/models`.

## Anthropic Provider

The Anthropic provider translates between the OpenAI format and [Anthropic's Messages API](https://docs.anthropic.com/en/docs/api-reference/messages/create). This translation is transparent to clients -- they send OpenAI-format requests and receive OpenAI-format responses regardless of which provider handles the request.

### Request Translation

| OpenAI field | Anthropic field | Notes |
|---|---|---|
| `model` | `model` | passed through |
| `messages` (role: system) | `system` | first system message extracted into Anthropic's top-level `system` field |
| `messages` (role: user) | `messages` (role: user) | |
| `messages` (role: assistant) | `messages` (role: assistant) | `tool_calls` become `tool_use` content blocks |
| `messages` (role: tool) | `messages` (role: user) | converted to `tool_result` content blocks keyed by `tool_use_id`; consecutive tool results are coalesced into a single user message |
| `tools` | `tools` | `function.parameters` becomes `input_schema` (defaults to an empty object schema when absent); non-function tools are skipped |
| `tool_choice` | `tool_choice` | `"auto"` -> `{"type":"auto"}`, `"required"` -> `{"type":"any"}`, `{"type":"function","function":{"name"}}` -> `{"type":"tool","name"}`; `"none"` omits tools entirely |
| `max_tokens` | `max_tokens` | defaults to 4096 if not set (Anthropic requires this field) |
| `temperature` | `temperature` | |
| `top_p` | `top_p` | |
| `stop` | `stop_sequences` | string or array |

Requests are sent to `POST {base_url}/v1/messages` with headers:
- `x-api-key: {api_key}`
- `anthropic-version: 2023-06-01`
- `Content-Type: application/json`

### Response Translation

| Anthropic field | OpenAI field | Notes |
|---|---|---|
| `id` | `id` | |
| `content[].text` | `choices[0].message.content` | text blocks are concatenated |
| `content[].tool_use` | `choices[0].message.tool_calls` | `input` is serialized to the `arguments` JSON string; `content` is `null` when only tool calls are present |
| `usage.input_tokens` | `usage.prompt_tokens` | |
| `usage.output_tokens` | `usage.completion_tokens` | |
| `stop_reason` | `choices[0].finish_reason` | `end_turn` and `stop_sequence` become `stop`; `max_tokens` becomes `length`; `tool_use` becomes `tool_calls` |

### Streaming Translation

Anthropic uses a different streaming event format than OpenAI. The gateway translates on the fly:

| Anthropic event | Action |
|---|---|
| `message_start` | captures the message ID for subsequent chunks |
| `content_block_start` (tool_use) | emitted as a chunk opening a tool call (`index`, `id`, `name`) |
| `content_block_delta` (text) | emitted as an OpenAI-format `chat.completion.chunk` with the delta text |
| `content_block_delta` (input_json_delta) | emitted as a chunk carrying a `tool_calls` argument fragment |
| `message_delta` | emitted as a chunk with the `finish_reason` |
| `message_stop` | emitted as the `[DONE]` sentinel |

### Model Listing

Anthropic does not have a public models listing endpoint. The provider returns a static list of current and legacy Claude models.

### Error Translation

Anthropic error types are mapped to the gateway's OpenAI-compatible error types:

| Anthropic error type | Gateway error type | HTTP status |
|---|---|---|
| `authentication_error` | `authentication_error` | 401 |
| `rate_limit_error` | `rate_limit_error` | 429 |
| `invalid_request_error` | `invalid_request_error` | 400 |
| `not_found_error` | `not_found_error` | 404 |
| (other) | `server_error` | 500 |

## Local / Self-Hosted Provider

The local provider is a direct pass-through to any OpenAI-compatible backend. Chat completions go to `POST {base_url}/v1/chat/completions`. This means Ollama, vLLM, llama-server, SGLang, or any server exposing this endpoint can be used.

Configured under the `local` key in the YAML config. The config key name does not restrict which backends can be used.

Each local endpoint's models are discovered from `GET {base_url}/v1/models` (the standard OpenAI-compatible endpoint), falling back to Ollama's native `GET {base_url}/api/tags` if needed, or declared in config. A request reaches a local endpoint only through the catalog, and only one that serves the requested model. A single `base_url` is a catalog of one endpoint, named `local`, and is health-checked like any other.

For the catalog, declarations, pools, and failover, see [docs/multi-endpoint.md](multi-endpoint.md).

## Streaming

All three providers support streaming via Server-Sent Events (SSE). When the client sends `"stream": true`, the gateway:

1. Sends the request to the upstream provider with streaming enabled
2. Sets SSE response headers:
   - `Content-Type: text/event-stream`
   - `Cache-Control: no-cache`
   - `Connection: keep-alive`
   - `X-Accel-Buffering: no` (disables nginx buffering)
3. Reads chunks from the provider as they arrive
4. Writes each chunk as a `data: {json}\n\n` SSE event, flushing after each one
5. Sends `data: [DONE]\n\n` when the stream completes

If an error occurs mid-stream, it is sent as an SSE event containing an error JSON object.

## Error Handling

All providers translate upstream errors into a consistent OpenAI-compatible format:

```json
{
  "error": {
    "message": "description of what went wrong",
    "type": "error_type",
    "param": null,
    "code": null
  }
}
```

Error types and their HTTP status codes:

| Error type | HTTP status | Typical cause |
|---|---|---|
| `invalid_request_error` | 400 | malformed request, missing model, provider not configured |
| `authentication_error` | 401 | invalid API key |
| `permission_error` | 403 | insufficient permissions |
| `not_found_error` | 404 | model not found |
| `rate_limit_error` | 429 | upstream rate limit hit |
| `server_error` | 500 | provider returned an unexpected error |
| `service_unavailable` | 503 | provider is down |

The gateway first tries to parse the upstream error response into this format. If that fails, it falls back to a generic error based on the HTTP status code.
