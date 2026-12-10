# Status Surface

The gateway reports what it knows about itself under `/gateway/v1`, beside the OpenAI-compatible `/v1` routes, on the same listeners and behind the same [virtual API keys](api-keys.md). It returns data, not presentation: rendering belongs to whoever reads it.

Nothing about the `/v1` routes changes. A completion's body does not say which local endpoint served it; root reads that from the request feed.

The surface's first reader is [`llm-gateway status`](#the-status-command).

## Routes

| Route | Needs | Returns |
|---|---|---|
| `GET /gateway/v1/snapshot` | `read-only` | the present: endpoints, models, hosted lists, in-flight requests, uptime |
| `GET /gateway/v1/window` | `read-only` | the last hour, per endpoint and per model, with refusals and health changes |
| `GET /gateway/v1/requests?after=<position>&limit=<n>` | `root` | the most recent completed requests, read from a position |

A key below the level a route needs gets `403 permission_error`, and the message names the level the route needs. With `api_keys` disabled the gateway is open and every caller reads at `read-only`, so the snapshot and window are readable and the request feed is not.

Errors use the same `APIError` envelope as `/v1`, so every reader handles one error shape. The surface is not OpenAI-shaped otherwise.

Nothing in the snapshot or the window is broken down by key or names one, so `read-only` and `root` receive the same bodies there. The request feed names keys and is root's alone.

## Wire Format

Bodies are JSON with snake-case field names. Times are RFC 3339 in UTC, and durations are float seconds in fields ending `_s`. A measurement that was not taken is left out of the body rather than written as zero. A reader should ignore fields it does not recognise: a newer gateway may add them, and the harness's hosts, GPUs, and engine states are expected to join this surface later.

The Go types are in the `status` package, which imports nothing from the gateway, so a reader can decode them without the gateway's dependencies.

## The Snapshot

```json
{
  "version": "v0.1.x [developer build]",
  "boot": "3f9a1c07",
  "started_at": "2026-12-09T10:00:00Z",
  "uptime_s": 5400,
  "in_flight": 1,
  "endpoints": [
    {
      "name": "box-5090",
      "state": "healthy",
      "probed_at": "2026-12-09T11:29:40Z",
      "probe_s": 0.012,
      "models_source": "declared",
      "models": ["qwen3.8-27b"],
      "mismatch": {"missing": [], "extra": ["qwen3.8-27b-fp8"]}
    }
  ],
  "models": [
    {"id": "qwen3.8-27b", "pool": ["box-3090", "box-5090"], "servable": true}
  ],
  "hosted": [
    {"provider": "openai", "state": "available", "fetched_at": "2026-12-09T11:20:00Z", "models": 112}
  ]
}
```

`boot` changes when the gateway restarts. `uptime_s` is measured by the gateway, so a reader need not trust its own clock.

Each endpoint appears in config order. `state` is `healthy` or `unhealthy`; it is a string so that later states, such as stopped or claimed, can be added without changing its type. `probed_at` and `probe_s` are the last health probe and how long it took. `models_source` is `declared` when the endpoint has a `models` declaration and `discovered` when its models come from its own listing; see [Multi-Endpoint](multi-endpoint.md#which-models-an-endpoint-serves). `mismatch` appears only for a declared endpoint whose listing disagrees with its declaration: `missing` holds declared ids the listing lacks, and `extra` holds listed ids the declaration lacks.

`models` is every model the local catalog holds, servable or not, with the endpoints that serve it. `servable` is true when at least one of them is healthy.

`hosted` is one entry per configured hosted provider. `state` is `unavailable` until its list has been fetched once, which is why a name the gateway cannot place is refused with a `503` naming that provider; see [Providers](providers.md#model-routing).

## The Window

An hour of one-minute buckets, held in memory and lost on restart.

`endpoints` and `models` are series, sorted by name, each holding only the buckets inside the hour, oldest first. There is a series for every local endpoint that has served a request in the hour and every model dispatched in it, local or hosted. A series with nothing in the hour is dropped. A name the gateway refused never makes a series.

| Field | Meaning |
|---|---|
| `start` | the bucket's minute |
| `requests`, `errors` | completions, and those that ended in an error |
| `duration_sum_s` | total duration of the bucket's completions |
| `ttft_count`, `ttft_sum_s` | streamed completions whose time to first token was measured, and its sum |
| `tps_count`, `tps_sum` | completions whose decode rate was measured, and the sum of those rates |
| `usage_count` | completions that reported token usage |
| `prompt_tokens`, `completion_tokens` | token sums over the `usage_count` completions only |

Sums sit beside counts rather than means, so a reader can combine buckets correctly; a mean is a sum over its own count. A zero count says nothing was measured in that minute, not that the measurement was zero. The timing definitions are in [Metrics](metrics.md).

`refusals` holds one-minute buckets of refusals counted by reason in `by_reason`. The reasons are `not_found` (no local endpoint serves the name and no hosted provider lists it), `list_unavailable` (a hosted provider's list could not be had), and `unavailable` (every endpoint serving the model failed). `recent` is the last 50 refusals with the model each asked for, which is how an owner sees that something keeps asking for a model that isn't there. `health` is the last 100 times an endpoint became healthy or unhealthy.

`bucket_s` is the bucket width, 60.

## The Request Feed

The last 1000 completed requests, each carrying what its [usage record](metrics.md#usage-records) carries -- key, run, provider, serving endpoint, model, streaming, tokens, duration, timing, completion id, error type -- plus `seq` and its completion time `at`. Refused requests write no usage record and are not in the feed.

A read returns `requests` oldest first, `next`, and `gap`. Pass `next` back as `after` to read only what has arrived since:

```
GET /gateway/v1/requests?after=3f9a1c07-1042&limit=100
```

A position is opaque. With no `after`, the read returns the most recent requests up to `limit`. `limit` defaults to 100, and a larger value is read as 1000. A position that does not parse, or a `limit` that is not a positive integer, is `400 invalid_request_error`.

`gap` is true when requests were missed since the position: the feed is bounded and dropped them, or the gateway restarted since the position was written. The read then starts from the oldest request the feed still holds. When nothing has arrived, `requests` is empty and `next` is the position asked from.

## The `status` Command

```
llm-gateway status [--url http://localhost:8080] [--key <key>] [--ca-cert <pem>] [--requests <n>] [--json]
```

Reads a running gateway's snapshot and window and prints them: the gateway's version, uptime, and requests in flight; each endpoint with its state, last probe, and models, and any declaration mismatch; each model with its pool and whether it is servable; a fifteen-minute summary per model of requests, errors, and mean duration, time to first token, and tokens per second; and the recent refusals. Ages and the fifteen minutes are measured on the gateway's clock, from its `started_at` and `uptime_s`.

| Flag | Meaning |
|---|---|
| `--url` | the gateway's address; default `http://localhost:8080` |
| `--key` | the virtual key to read with; default `$LLM_GATEWAY_KEY`, so it need not sit in shell history |
| `--ca-cert` | PEM file of the certificate authority to trust for an `https` gateway; see [Configuration](configuration.md#top-level-keys) for `tls` |
| `--requests <n>` | also print the last *n* entries of the request feed, which needs a `root` key |
| `--json` | print `{"snapshot": ..., "window": ...}`, each part exactly as the gateway sent it, plus `"requests"` with `--requests` |

The key needs `read-only`; with `api_keys` disabled no key is needed. A key below a route's level prints the gateway's refusal, which names the level the route needs, and exits non-zero. Fields a newer gateway adds are ignored.

The command reaches the gateway by URL. To read a gateway served over a zrok private share, run `zrok2 access private` for its share and point `--url` at the address it gives.
