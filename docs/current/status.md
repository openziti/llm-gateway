# Status Surface

The gateway reports what it knows about itself under `/gateway/v1`, beside the OpenAI-compatible `/v1` routes, on the same listeners and behind the same [virtual API keys](api-keys.md). It returns data, not presentation: rendering belongs to whoever reads it. With a `root` key the same surface also [controls](#control) the inference hosts.

Nothing about the `/v1` routes changes. A completion's body does not say which local endpoint served it; root reads that from the request feed.

The surface's first reader is [`llm-gateway status`](#the-status-command).

## Routes

| Route | Needs | Returns |
|---|---|---|
| `GET /gateway/v1/whoami` | any valid key | the key's name, level, and [models](#who-am-i), and the gateway's version |
| `GET /gateway/v1/snapshot` | `read-only` | the present: endpoints, models, hosted lists, hosts, in-flight requests, uptime |
| `GET /gateway/v1/window` | `read-only` | the last hour, per endpoint, per model, and per GPU, with refusals and health changes |
| `GET /gateway/v1/requests?after=<position>&limit=<n>` | `root` | the most recent completed requests, read from a position |
| `GET /gateway/v1/actions` | `root` | the most recent [control actions](#the-actions-log) |
| `POST /gateway/v1/hosts/...` | `root` | starts and stops engines, and claims and releases GPUs; see [Control](#control) |

A key below the level a route needs gets `403 permission_error`, and the message names the level the route needs. With `api_keys` disabled the gateway is open and every caller reads at `read-only`, so `whoami`, the snapshot, and the window are readable, the request feed and actions log are not, and nothing can be controlled.

Errors use the same `APIError` envelope as `/v1`, so every reader handles one error shape. The surface is not OpenAI-shaped otherwise.

Nothing in the snapshot or the window is broken down by key or names one. The snapshot does depend on the key's level in one way: who claimed a GPU and the note they left, and who last started or stopped an engine and why, are included only for `root`. A `read-only` key sees that a GPU is claimed and since when. The window is the same for both. The request feed and the actions log name keys and are root's alone.

## Wire Format

Bodies are JSON with snake-case field names. Times are RFC 3339 in UTC, and durations are float seconds in fields ending `_s`. A measurement that was not taken is left out of the body rather than written as zero. A reader should ignore fields it does not recognise, since a newer gateway may add them.

The Go types are in the `status` package, which imports nothing from the gateway, so a reader can decode them without the gateway's dependencies.

## Who Am I

Any valid key may ask what it is, a `consumer` included, so a client need not find its level or its models by being refused.

```json
{
  "name": "guest",
  "level": "consumer",
  "models": ["qwen3.8-27b"],
  "version": "v0.2.0",
  "hash": "94a7157"
}
```

`models` is every model the key may use: the local catalog's, servable or not, and those on the hosted lists the gateway holds, kept to the key's [`allowed_models`](api-keys.md#model-restrictions). It leaves out `auto`, which is not a model but a request for [semantic routing](semantic-routing.md) to choose one. `/v1/models` is not filtered by key.

`version` and `hash` are the gateway's release and the commit it was built from, and both are empty in a developer build. With `api_keys` disabled, `name` is empty, `level` is `read-only`, and every model is listed.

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
      "state": "ready",
      "engine": "box-5090/qwen",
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
  ],
  "hosts": [
    {
      "name": "box-5090",
      "reachable": true,
      "polled_at": "2026-12-09T11:29:58Z",
      "grace_s": 120,
      "gpus": [
        {
          "index": 0,
          "uuid": "GPU-6f1c...",
          "name": "NVIDIA GeForce RTX 5090",
          "memory_used_mib": 29100,
          "memory_total_mib": 32607,
          "other_mib": 410,
          "utilization_pct": 62
        }
      ],
      "engines": [
        {
          "name": "qwen",
          "gpus": [0],
          "state": "ready",
          "since": "2026-12-09T08:02:11Z",
          "endpoints": ["box-5090"],
          "last_change": {"when": "2026-12-09T08:02:11Z", "verb": "start", "by": "michael", "why": "gpu 0 released"}
        }
      ],
      "claims": []
    }
  ]
}
```

`boot` changes when the gateway restarts. `uptime_s` is measured by the gateway, so a reader need not trust its own clock.

Each endpoint appears in config order. `state` is `healthy` or `unhealthy`, or, for an endpoint linked to an engine, that engine's state from the [table below](#hosts). `engine` names the engine as `<harness>/<engine>`, and is left out for an endpoint with none. `probed_at` and `probe_s` are the last health probe and how long it took. `models_source` is `declared` when the endpoint has a `models` declaration and `discovered` when its models come from its own listing; see [Multi-Endpoint](multi-endpoint.md#which-models-an-endpoint-serves). `mismatch` appears only for a declared endpoint whose listing disagrees with its declaration: `missing` holds declared ids the listing lacks, and `extra` holds listed ids the declaration lacks.

`models` is every model the local catalog holds, servable or not, with the endpoints that serve it. `servable` is true when at least one of them is healthy and [in rotation](multi-endpoint.md#out-of-rotation).

`hosted` is one entry per configured hosted provider. `state` is `unavailable` until its list has been fetched once, which is why a name the gateway cannot place is refused with a `503` naming that provider; see [Providers](providers.md#model-routing).

### Hosts

`hosts` has one entry per configured [harness](configuration.md#inference-hosts), in config order, and is left out when there are none. The gateway asks each harness for its state every three seconds and answers from the last reply. `polled_at` is when that reply came, and `grace_s` is how long that host lets a claim wait.

Each GPU carries its name, memory in use and in total, and utilization. `other_mib` is the memory in use that does not belong to the host's engines; [GPU reporting](harness.md#gpu-reporting) says what it includes. The figures are left out when the host has none to report.

Each engine joins what its harness says with what the gateway knows of the endpoints it stands behind:

| State | Meaning |
|---|---|
| `ready` | running, and its endpoint is answering |
| `loading` | running, and its endpoint has not answered since it started |
| `unresponsive` | running, its endpoint had been answering, and no longer is |
| `running` | running, with no endpoint for the gateway to ask |
| `draining` | still running, and being sent no new requests, because its GPU is claimed or it is [being stopped](#control) |
| `stopped` | not running, and nothing is wrong |
| `claimed` | stopped because its GPU is claimed, even if its runner says it failed while being stopped |
| `failed` | its runner reports that it failed |
| `unknown` | its harness cannot be reached, or does not know an engine the config names |

`since` is when the engine entered the state its harness reports, so a `loading` engine's `since` is when it was started. `endpoints` lists the endpoints it stands behind. An engine with several is `ready` when they all are, and otherwise takes the state of the first that is not. `last_change` is the last start or stop the harness made, and is for `root` only.

Each claim has its `gpu`, its `state` (`pending` or `held`), and its `since`, with `grace_until` while it is pending. `stopped` lists the engines that start when it is released. `conflicts` lists engines running on the GPU while it is held, which means that the GPU is not actually free. `by` and `note` are for `root` only. [Claims](harness.md#claims) describes how they work.

When a harness does not answer, `reachable` is false, `polled_at` says when it last did, its GPUs and claims are not shown, and its engines are `unknown`. Their endpoints go back to plain `healthy` or `unhealthy`, and inference carries on.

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

`gpus` holds a series for every GPU that reported figures in the hour, named `<harness>/<index>`, and is left out when there are none. Each bucket has `samples`, one for each time its harness answered, and the sums `utilization_sum` in percent, and `memory_used_sum` and `other_sum` in MiB.

`bucket_s` is the bucket width, 60.

## The Request Feed

The last 1000 completed requests, each carrying what its [usage record](metrics.md#usage-records) carries -- key, run, provider, serving endpoint, model, streaming, tokens, duration, timing, completion id, error type -- plus `seq` and its completion time `at`. Refused requests write no usage record and are not in the feed.

A read returns `requests` oldest first, `next`, and `gap`. Pass `next` back as `after` to read only what has arrived since:

```
GET /gateway/v1/requests?after=3f9a1c07-1042&limit=100
```

A position is opaque. With no `after`, the read returns the most recent requests up to `limit`. `limit` defaults to 100, and a larger value is read as 1000. A position that does not parse, or a `limit` that is not a positive integer, is `400 invalid_request_error`.

`gap` is true when requests were missed since the position: the feed is bounded and dropped them, or the gateway restarted since the position was written. The read then starts from the oldest request the feed still holds. When nothing has arrived, `requests` is empty and `next` is the position asked from.

## Control

A `root` key can start and stop the engines on any host in the snapshot, and claim and release its GPUs. The gateway passes each request on to that host's [harness](harness.md), which acts only on what its own config declares.

| Route | Body | Does |
|---|---|---|
| `POST /gateway/v1/hosts/{harness}/engines/{engine}/start` | `why` | starts the engine, and probes its endpoints at once |
| `POST /gateway/v1/hosts/{harness}/engines/{engine}/stop` | `why` | drains the engine, then stops it |
| `POST /gateway/v1/hosts/{harness}/gpus/{index}/claim` | `note`, `grace` | [claims](harness.md#claims) the GPU |
| `POST /gateway/v1/hosts/{harness}/gpus/{index}/release` | none | releases it, and starts what the claim stopped |

```bash
curl -X POST http://localhost:8080/gateway/v1/hosts/box-5090/gpus/0/claim \
  -H "Authorization: Bearer $OWNER_KEY" -d '{"note": "rendering"}'
```

The body is a JSON object, and every field in it is optional, as is the body itself. A field the route does not know is refused. `grace` is `host`, the default, for the host's own grace, or `none`. The harness records the key's name as who asked.

A successful request answers `200` with the host as the next snapshot would show it. A start and a release answer once systemd has started the engines, which says nothing about the model being loaded: the engine is `loading` until its endpoint answers. A claim answers as soon as it is made, usually still `pending`.

**A stop drains first.** The engine's endpoints go [out of rotation](multi-endpoint.md#out-of-rotation) at once and the route answers with the engine `draining`. The gateway asks the harness to stop it when the requests in flight on those endpoints have finished, or when the host's `grace_s` has passed, and then any still in flight is cut. How the stop ended is in the [actions log](#the-actions-log). If it failed, an engine that is still running goes back into rotation. An engine with no endpoint is never `draining`: the gateway can't see who is using it, so a stop does not wait out the grace, and it is stopped within a second or so. A stop can't be called off: while one is under way, another stop or a start of that engine is refused with a `409`, so wait for it to end and start the engine again. The gateway keeps the stop in memory only, so one that restarts during the drain forgets it, and the engine runs on until it is asked again.

| Status | When |
|---|---|
| `400` | the body is not a JSON object the route understands, or the harness does not know the `grace` |
| `403` | the key is below `root`, or `api_keys` is disabled |
| `404` | the gateway does not know the harness, or the harness has not reported that engine or GPU |
| `409` | a claim refuses the request, and the message names the claim; there is no claim to release; or the engine is being stopped |
| `500` | the harness could not do it, with what systemd said |
| `503` | the harness cannot be reached, and the message names it |

A refusal or failure from the harness is passed through with its own status and message. After a `503` for a request that had already been sent, the harness may still have acted on it, so read the snapshot before asking again.

### The Actions Log

`GET /gateway/v1/actions` returns the last 100 control actions in `actions`, oldest first. They are held in memory and lost on restart.

| Field | Meaning |
|---|---|
| `at` | when it was asked for |
| `by` | the name of the key that asked |
| `verb` | `start`, `stop`, `claim`, or `release` |
| `target` | `<harness>/<engine>`, or `<harness>/<index>` for a GPU |
| `why` | the reason given, or a claim's note |
| `outcome` | `pending` until it ends, then `ok` or `failed`. A stop is `pending` while its engine drains |
| `error` | why it failed; left out otherwise |

A refused or failed action is logged like any other. One refused with a `403`, or whose body could not be read, is not. An `ok` claim was made; whether it is `held` yet is in the snapshot.

The log covers what went through this gateway. A claim made [at the machine](harness.md#claims) is not in it. It shows in the snapshot for as long as it lasts, with who made it and the note, and the harness writes every request it is given to its own log on the host.

## The `status` Command

```
llm-gateway status [--url http://localhost:8080] [--key <key>] [--ca-cert <pem>] [--requests <n>] [--json]
```

Reads a running gateway's snapshot and window and prints them: the gateway's version, uptime, and requests in flight; each endpoint with its state, last probe, and models, and any declaration mismatch; each host with whether it can be reached, its GPUs with their memory, use, and memory held by something else, its engines with their states, and its claims with their age; each model with its pool and whether it is servable; a fifteen-minute summary per model of requests, errors, and mean duration, time to first token, and tokens per second; and the recent refusals. Ages and the fifteen minutes are measured on the gateway's clock, from its `started_at` and `uptime_s`.

| Flag | Meaning |
|---|---|
| `--url` | the gateway's address; default `http://localhost:8080` |
| `--key` | the virtual key to read with; default `$LLM_GATEWAY_KEY`, so it need not sit in shell history |
| `--ca-cert` | PEM file of the certificate authority to trust for an `https` gateway; see [Configuration](configuration.md#top-level-keys) for `tls` |
| `--requests <n>` | also print the last *n* entries of the request feed, which needs a `root` key |
| `--json` | print `{"snapshot": ..., "window": ...}`, each part exactly as the gateway sent it, plus `"requests"` with `--requests` |

A `root` key also sees who made each claim, and the note. The key needs `read-only`; with `api_keys` disabled no key is needed. A key below a route's level prints the gateway's refusal, which names the level the route needs, and exits non-zero. Fields a newer gateway adds are ignored.

The command reaches the gateway by URL. To read a gateway served over a zrok private share, run `zrok2 access private` for its share and point `--url` at the address it gives.
