# Virtual API Keys

Virtual API keys are gateway-issued bearer tokens that identify clients and optionally restrict which models and semantic routes they may use. They are independent of upstream provider credentials: clients send a virtual key to llm-gateway, and the gateway uses its own provider credentials after the request is authorized.

Clients send the key in the standard header:

```http
Authorization: Bearer sk-gw-example
```

Existing OpenAI-compatible clients work without protocol changes. When `api_keys` is omitted or `enabled: false`, authentication is disabled and the gateway remains open. `enabled: false` is an explicit off for the whole block: its inline keys are inert, their levels and restrictions are ignored, and every caller reads the [status surface](status.md) at `read-only`.

## Inline Configuration

The smallest configuration keeps keys in the main gateway file:

```yaml
api_keys:
  enabled: true
  keys:
    - name: alice
      key: "${ALICE_GATEWAY_KEY}"
      allowed_models: ["claude-*", "gpt-*"]
      allowed_routes: ["coding", "general"]

    - name: breakglass
      key: "sk-gw-breakglass-example"
```

Inline keys are loaded once at startup and are not re-read. They are useful for a break-glass credential; use a [file or HTTP key source](key-sources.md) for keys that must be added, changed, or revoked without restarting the gateway.

The complete `api_keys` subtree is decoded strictly. Unknown fields, duplicate fields, missing required values, and values that require type coercion fail startup rather than being ignored. `${VAR}` references in inline `key` values are expanded once while the configuration loads; a non-empty reference that resolves empty is an error.

## Key Format and Storage

`llm-gateway genkey` generates a high-entropy key with the conventional `sk-gw-` prefix:

```bash
llm-gateway genkey
# sk-gw-a1b2c3d4e5f6...
```

The prefix identifies the credential to humans but is not required. A plaintext key must match the HTTP bearer-token `b64token` grammar: letters, digits, `-`, `.`, `_`, `~`, `+`, and `/`, followed by any trailing `=` padding. Whitespace, control characters, and non-ASCII values are rejected because an HTTP `Authorization` header cannot carry them reliably.

Inline configuration necessarily contains plaintext, but the resident store does not. The gateway validates and SHA-256 hashes each key while loading it, hashes each presented bearer token once, and compares digests. External sources may publish the digest directly with `key_sha256`; see [Key Sources](key-sources.md).

## Identity and Restrictions

`name` is the stable attribution identity used in request and token metrics, usage records, and routing logs. It must be non-empty and is compared exactly: case, whitespace, and Unicode form are not normalized. Renaming a record moves future observations to a new identity. Publishing two records with one name is appropriate during a key-rotation window, but otherwise merges their attribution.

### Model Restrictions

`allowed_models` contains glob patterns in Go's `path.Match` dialect. An absent or empty list permits every model. A non-empty list permits a resolved model when any pattern matches; malformed patterns reject the key document.

The dialect treats `/` as a separator, so neither `*` nor `?` crosses it. In particular, `allowed_models: ["*"]` does **not** match a provider-namespaced model such as `meta-llama/Llama-3-70B`. Use a pattern such as `meta-llama/*`, `*/*`, or an explicit model name when slash-containing IDs should be allowed. Omitting `allowed_models` is the only spelling that is unconditionally unrestricted.

Permission is checked after semantic routing and aliases resolve to a concrete model, but before provider dispatch. A rejected model returns 403.

### Route Restrictions

`allowed_routes` contains exact semantic-route names, not patterns. An absent or empty list permits every route. When semantic routing selects a route outside the list, the gateway returns 403 rather than silently choosing a fallback. Explicit-model requests have no semantic route, so route restrictions do not reject them; the concrete-model check still applies.

## Levels

A key carries a level, and the level decides what it may read and do on the [status surface](status.md). It governs nothing else: `allowed_models` and `allowed_routes` go on governing inference exactly as above, whatever a key's level.

| Level | May use |
|---|---|
| `consumer` | inference, and [asking what the key is](status.md#who-am-i). The default, and what every key without a level is. |
| `read-only` | inference, plus the status snapshot and window. |
| `root` | inference, the snapshot and window, plus the request feed and actions log, which name keys, and [control](status.md#control) of the inference hosts. |

A `read-only` caller can find out whether a host is up without seeing anyone else's key name or any per-key usage figures. Its own key name comes back from [`whoami`](status.md#who-am-i).

A `root` key can start and stop every engine and claim and release every GPU on the hosts listed under [`harnesses`](configuration.md#inference-hosts), and its name goes on what it does, in the [actions log](status.md#the-actions-log) and on the host. It can do no more than that to a host: a harness acts only on the engines its own config declares. In the snapshot it also sees who claimed a GPU, the note, and who last started or stopped each engine and why.

```yaml
api_keys:
  enabled: true
  keys:
    - name: michael
      key: "${OWNER_KEY}"
      level: root
    - name: guest
      key: "${GUEST_KEY}"
      level: read-only
      allowed_models: ["qwen3.8-27b"]
```

**Levels come only from the gateway's own config.** An inline key may carry `level`; a record from a [file or HTTP key source](key-sources.md) cannot, and a source document whose record has a `level` field is refused whole, as any unknown field is. Every source record is therefore a `consumer`. This keeps a remote key source from minting an owner, and leaves the published key-source contract unchanged. An unknown level in config fails startup.

The cost is that adding, removing, or changing a key above `consumer` means editing the config and restarting the gateway, which also empties the status window and request feed, both held in memory. Elevated keys that reload with the sources are not built; that is an accepted residual of keeping levels out of source records.

With `api_keys` disabled the gateway is open and every caller reads the status surface at `read-only`. The request feed, the actions log, and control need keys enabled and a `root` key.

## Expiry and Revocation

File and HTTP source records may carry `expires_at`. A key is expired at the timestamp's exact boundary and returns the same 401 response as an unknown key. Expiry is checked during lookup, so it does not wait for the next source refresh. Inline keys do not yet expose `expires_at`.

Revocation is deletion from a source. A source refresh installs its complete current set atomically; removing a record removes that source's claim on the next successful refresh. A request that already authenticated completes against the record it received even if a later snapshot revokes the key mid-flight.

## Authentication Flow

```mermaid
flowchart TD
    req[client request] --> mw{auth middleware}
    mw -- "/health or /metrics" --> pass[pass through]
    mw -- "api_keys disabled" --> pass
    mw -- "header missing or malformed" --> e401[401 authentication_error]
    mw -- "unknown or expired key" --> e401
    mw -- "key valid" --> identity[attach key record to request]
    pass --> handlers[handler pipeline]
    identity --> restrictions{resolved model and route allowed?}
    restrictions -- no --> e403[403 permission_error]
    restrictions -- yes --> handlers
```

`/health` and `/metrics` remain unauthenticated. The status routes under `/gateway/v1` are authenticated like `/v1`, and each but `whoami` then checks the key's [level](#levels).

`/metrics` staying open is an accepted gap. It is off unless `metrics.enabled` is set, but with the exporter on, anyone who can reach the gateway can read its per-key counters, a guest included. It is not closed by a level because the levels are a ladder, and a scraper wants per-key numbers without the root level's other reach, which the ladder doesn't express. Expose `/metrics` only where its readers may see key names.

## Error Responses

Errors use the OpenAI-compatible envelope:

| Scenario | Status | Error type |
|---|---:|---|
| Missing or malformed `Authorization` header | 401 | `authentication_error` |
| Unknown or expired key | 401 | `authentication_error` |
| Model not allowed | 403 | `permission_error` |
| Route not allowed | 403 | `permission_error` |
| Level does not permit a status route | 403 | `permission_error` |

The unknown and expired cases are intentionally indistinguishable to clients.

## Logging and Metrics

The validated key name appears in semantic-routing log lines, per-request usage records, and as the `key` attribute on `llm_gateway.requests`, `llm_gateway.request.duration`, `llm_gateway.tokens.prompt`, and `llm_gateway.tokens.completion`. Secret values and digests are never logged. Source freshness, reload results, exclusion, resident-record metrics, and usage records are documented in [Key Sources](key-sources.md) and [Metrics](metrics.md).

## Not Yet Implemented

- Per-key filtering of `/v1/models` responses
- Expiry on inline configuration keys and advance-expiry warnings
- Plaintext-free inline configuration
- Per-key rate limiting
- Per-key spend limits
- Cancelling in-flight work when a key is revoked
