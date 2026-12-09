# Local Inference: The Hub — Work Order

This translates [`local-inference-hub.md`](local-inference-hub.md) into concrete code against this repo. The spec fixes the shape: a catalog that is the only route to a local endpoint, routing by where a model is known to live, one metering point that gains the serving endpoint and its timing, a status surface under `/gateway/v1`, a read-only key level, and one TLS rule for the whole binary. This document adds the types, the mechanisms the spec left open, five stages, and the tests.

It is sized to the posture recorded on 2026-12-08: this is a prototype aimed at a working example. Where a more defensive mechanism was available and the spec does not need it, it is not here. Where a finding's fix could be a sentence or a mechanism, the sentence was written.

The wire shapes were fixed after reading the client spec's "What the Hub Gains" and the harness spec's "What the Status Surface Gains", since both add to this surface. Where this work order goes beyond the spec it says so in [Additions Beyond the Spec](#additions-beyond-the-spec).

## Before Stage 1: Two Trials

The spec names two things that have been read about and not tried, both arising only when endpoints are reached over zrok. Neither changes the code in the stages below, and neither blocks starting them. Neither needs the lab: `cmd/dummy-model` stands in for an engine, and the development machine's zrok environment (`~/.zrok2`) is enabled against the production service. `zrok2 create share -b <mode>` makes a share with no backend running, and `-b` takes `proxy` and `tcpTunnel`. The implementer runs both trials before stage 1, removes every share it creates, and records the outcomes in the project journal. An outcome that calls for a ruling goes to Michael; stage 1 does not wait for it.

**A dead engine behind a share.** Put a share in front of a stopped engine, once in zrok's proxy backend mode and once in its tcp tunnel mode, and send a completion through an endpoint configured with that share's token. A refused or broken connection is a network error to `isNetworkError` and fails over to the pool's other member. A `502` from the share is an application error and does not. If tunnel mode gives the broken connection, the example's engine shares are made in tunnel mode and nothing else changes. If neither mode does, the "engine stopped by hand" scenario fails over zrok, and whether a `502` from a share counts as a network failure is a `failover-network-only` ruling for Michael before the example is attempted.

**An access to a share whose host is down.** With the host's share persistent and its backend stopped, start the hub. If the access is created, the hub boots with that host down and marks it unhealthy at the first probe. If it is not, the example requires every zrok-reached host up when the hub starts, which is the deferred "booting without overlay-dialed backends" coming due; say so on the epic card.

## The Catalog

`providers/multiLocal.go` becomes the catalog. `MultiLocal` and `roundRobinTransport` go, because their names describe what is being removed: a rotation that does not look at the model. The single-`base_url` local provider stops being a separate path and becomes a pool of one.

### Configuration

`gateway/config.go`:

```go
type LocalConfig struct {
    BaseURL        string
    ZrokShareToken string
    AgoraTunnel    string
    CACert         string `dd:"ca_cert"`
    Models         []string // single form: declares the pool of one
    Endpoints      []LocalEndpointConfig
    HealthCheck    *HealthCheckConfig
}

type LocalEndpointConfig struct {
    Name           string
    BaseURL        string
    ZrokShareToken string
    AgoraTunnel    string
    CACert         string `dd:"ca_cert"`
    Weight         int
    Models         []string // nil: discovered; non-nil: declared
}
```

`dd` keeps omitted and empty apart: an omitted `models` binds to a nil slice and `models: []` to an empty non-nil one. That was checked with `dd.MergeYAML` on v1.0.2; `LoadConfig` reaches the struct through `dd.Merge` from a decoded map, and a stage 1 config test pins the same distinction through `LoadConfig` itself.

`validateProviders` gains the boot errors the spec's error tier names, each directed:

- an endpoint with an empty `name`, or two endpoints with the same one;
- `models` present but empty, or holding an empty or whitespace-only id;
- a top-level `providers.local.models` in multi-endpoint mode, alongside the existing checks for a top-level `agora_tunnel` or `zrok_share_token` there ("move it onto an endpoint").

The pool of one is named `local`. Health-check settings now apply to it too.

### Endpoint model state

Each endpoint carries what it serves and where that came from:

```go
// providers/endpoint.go
type endpoint struct {
    name     string
    local    *Local
    weight   int
    declared []string // nil when the endpoint is discovered

    mu               sync.RWMutex
    healthy          bool
    consecutiveFails int
    nextCheck        time.Time
    listed           []Model       // last successful listing, kept while unhealthy
    probedAt         time.Time
    probeTook        time.Duration
}
```

An endpoint's models are its declaration when it has one, and otherwise `listed`. `listed` is replaced only by a successful probe, so a discovered endpoint keeps its last list while it is down, and one that has never answered since boot has none.

A declared endpoint is still probed and its listing still kept, because that is how a mismatch is seen. The mismatch is two lists: declared ids the listing lacks, and listed ids the declaration lacks. It is reported in the snapshot whenever either is non-empty, and logged once each time it changes, not on every probe — an endpoint declared because it answers to a name it does not list would otherwise log forever. An endpoint that has not listed successfully since boot has no mismatch, since there is nothing yet to compare; a host that is simply off is not misconfigured.

### Pools and selection

```go
// providers/catalog.go
type Catalog struct {
    endpoints    []*endpoint // config order
    index        atomic.Pointer[catalogIndex]
    interval     time.Duration
    timeout      time.Duration
    onTransition func(endpoint string, healthy bool, at time.Time)
    // lastCheckAt, cancel, done as MultiLocal had them
}

type catalogIndex struct {
    pools  map[string]*pool // by exact model id
    models []Model          // listing order: endpoint config order, first occurrence wins
}

// providers/pool.go
type pool struct {
    model    string
    members  []*endpoint // unique, config order
    rotation []*endpoint // weighted expansion of members
    counter  atomic.Uint64
}
```

The index is immutable and swapped whole. It is rebuilt after a probe pass in which any endpoint's model set changed, which for a declared-only lab is never after boot. Rotation counters restart when a pool is rebuilt; nothing depends on their continuity. Model ids match exactly, as the catalog's keys; the old prefix table's case folding does not carry over.

A pool dispatch tries each member at most once. It walks the weighted rotation from the counter, skipping unhealthy members and members already tried. A network error, as `isNetworkError` classifies it today and unchanged, marks the member unhealthy and moves on. Any other error returns at once, and that member is the one that answered. When no member is healthy at the start, exactly one attempt goes to the pool's first member, which is the documented best-effort rule moved inside the pool. When every attempt has failed with a network error, the dispatch returns:

```go
// providers/unavailableError.go
// UnavailableError is the hub's own answer for a model the catalog holds
// that no endpoint could serve. it never names an endpoint.
type UnavailableError struct {
    Model  string
    Reason string // "no endpoint serving it could be reached"
}
```

It renders as a `503` `service_unavailable` APIError naming the model and the reason. Endpoint names stay out of it: a consumer has no need for the lab's host names, which is why telling an inference client its endpoint is deferred.

Health changes go through one method on `endpoint` that reports whether the state flipped, and the catalog calls `onTransition` when it did, from the probe loop and from the request path alike. The gateway sets the hook; the catalog does not import it.

### The probe

The probe becomes `ep.local.ListModels(ctx)` under the health-check timeout. Healthy means it returned without error, and its result becomes `listed`. That is the same two paths the probe uses today, `/v1/models` and then `/api/tags`, with one narrowing: a `200` whose body does not decode is now unhealthy rather than healthy. Backoff, the long-gap stagger, and the default interval and timeout (60s and 30s in code; `multi-endpoint.md` says 30s and 5s and is corrected) do not change. Each probe records `probedAt` and `probeTook`.

### Boot

`NewCatalog` runs the first probe of every endpoint concurrently and returns when all have answered or timed out, so the catalog is filled before any listener opens. Later passes run on today's sequential loop. Two things need this. A discovered model must be routable on the first request rather than refused until a probe happens to run. And semantic routing embeds its route exemplars inside `gateway.New`, through the catalog, so the embedding model has to be known by then. `docs/current/multi-endpoint.md` already says an initial check runs before any request is served; today it runs in a goroutine and that is not quite true.

The cost is boot time. An endpoint that drops packets rather than refusing holds boot for one probe timeout, 30 seconds by default.

### Calls made on the hub's own behalf

The embedding and classifier clients select through the catalog by the model each is configured with:

```go
// HTTPClient returns a client whose transport dispatches each request to the
// pool for model, chosen at request time, with the same per-pool failover.
func (c *Catalog) HTTPClient(model string) *http.Client
```

The transport keeps what `roundRobinTransport` got right: the request is retargeted at the chosen member's `base_url` over that member's own transport, each attempt gets a fresh body from `GetBody`, a body that cannot be replayed is not replayed, and the response is buffered so a mid-read failure is caught inside the retry loop. A model the catalog does not hold is an error from the transport, which semantic routing already logs and falls through on. At boot the same error fails exemplar embedding, as an unreachable embedding backend does today.

`resolveRoutingProvider("local")` takes the model as a parameter and returns `catalog.HTTPClient(model)`. The base URL it hands the routing clients is the first endpoint's, as `PrimaryBaseURL` did; the transport replaces scheme and host on every request, which `overlay-in-the-transport`'s boundary already names as endpoint selection.

Routing clients configured with `provider: openai` are unchanged. The operator named the provider, so nothing is being chosen, and the rule that a hosted provider is sent only the models it lists, which governs choosing a provider for a name, does not apply to them.

## Routing

`providers/router.go` is rewritten around where a model lives.

### Hosted lists

```go
// providers/modelList.go
// ModelList holds one hosted provider's model list, fetched and kept current
// in the background. requests read it; they never fetch it.
type ModelList struct { /* provider, mu, models, byID, fetchedAt, lastErr */ }

func (l *ModelList) Holds(model string) (held, known bool) // known is false until the first fetch succeeds
```

Each configured hosted provider gets one. The first fetch runs at boot beside the catalog's first pass, under a 15-second timeout, and a failure there is logged and not fatal. Until a fetch succeeds the list is *unavailable*, and it is retried every 30 seconds. Once it has succeeded it is refreshed every 10 minutes, and a failed refresh keeps the last list and logs. These are constants.

OpenAI's list is its existing live `ListModels`, now called on that schedule instead of per request.

**Anthropic's list is fetched too, and the compiled one is deleted.** Anthropic serves `GET /v1/models` (read from its API reference on 2026-12-08; the comment in `anthropic.go` saying otherwise is wrong). It pages: `limit` up to 1000, and `has_more` with `last_id` passed back as `after_id`. By default it lists active and deprecated models and leaves out retired ones, which Anthropic would refuse anyway. `Anthropic.ListModels` requests `limit=1000` with the provider's existing `x-api-key` and `anthropic-version` headers, follows `has_more`, and maps each item's `id` and `created_at` into a `Model` with `owned_by: anthropic`. One mechanism then serves both hosted providers, and a Claude model newer than the binary routes as soon as Anthropic lists it. The cost lands where the spec's seam census already said it would: a deployment whose Anthropic `base_url` points at something with no `/v1/models` has no Anthropic list at all, and its Claude names are refused with the list-unavailable `503`.

### Route and refusals

```go
type Router struct {
    catalog *Catalog     // nil without a local provider
    hosted  []hostedRoute // openai, then anthropic, as configured
}

type Route struct {
    Type     ProviderType
    provider Provider // hosted
    pool     *pool    // local
    endpoint string   // set by a local dispatch: the member that answered
}

func (r *Route) ChatCompletion(ctx context.Context, req *ChatCompletionRequest) (*ChatCompletionResponse, error)
func (r *Route) ChatCompletionStream(ctx context.Context, req *ChatCompletionRequest) (<-chan StreamEvent, error)
func (r *Route) Endpoint() string // "" for hosted, and before a local dispatch has answered

type Refusal struct {
    Reason string // "not_found", "unavailable", "list_unavailable"
    Err    *APIError
}

func (r *Router) Route(model string) (*Route, *Refusal)
func (r *Router) Models() []Model
```

`Route` decides in the spec's order. The catalog holds the model: a local route to its pool. Otherwise the first hosted provider whose list holds it: a hosted route. Otherwise, if any configured hosted list is unavailable, a `list_unavailable` refusal, a `503` naming the provider whose list could not be had; and if none is, a `not_found` refusal, a `404` `not_found_error`. The prefix table is deleted, along with `ErrProviderNotConfigured`'s only caller.

A `Route` is made per request, so the endpoint that served is a field on it and not something carried in the context. `Provider` keeps `ListModels` for the hosted lists to call; the catalog is not a `Provider`.

The handler calls `Route` exactly where it calls `g.router.Route` today: after capability resolution, semantic routing, and the `allowed_models` check. A refusal is written with `providers.WriteError`, counted in the window by reason and model, and writes no usage record.

**The pool-exhausted `503` is a refusal too.** The spec lists it among the three, and refusals write no usage record. It differs from the other two in that an attempt was made, since the one-attempt rule always makes one. The handler recognizes `*UnavailableError` from a dispatch, writes it, and counts it as an `unavailable` refusal. Today that case writes a usage record with `server_error` and answers `500`; both change, and the changelog says so.

### `/v1/models`

`handleModels` answers from `g.router.Models()`: the catalog's models in listing order, then OpenAI's held list, then Anthropic's, each deduplicated against what came before so a local model shadows a hosted one of the same name, then `auto` as today. No endpoint or hosted API is called per request. A declared model with no listing behind it is emitted as `{id, object: "model", owned_by: "local"}`; a discovered one keeps what its backend said.

## Measurement

### Which endpoint served

`Route.Endpoint()`, read after the completion path returns. For a local route it is the member that produced the final answer, success or application error. It is empty for a hosted route and for a pool that was exhausted.

### Timing

The spec left these to the work order, and the review asked for a stated denominator and for absence that cannot be read as zero.

**Time to first token** is measured on streamed requests only: from the moment the handler calls `ChatCompletionStream` to the moment it writes the first chunk carrying output, meaning a delta with non-empty `content` or any `tool_calls`. A role-only opening chunk is not output. Failover attempts fall inside it, because the user waited through them. A request that was not streamed has none.

**Tokens per second** is the completion token count divided by the seconds from that first output chunk to the stream's `[DONE]`. It exists only for a streamed request that finished cleanly, reported usage, produced output, and spent a non-zero interval doing it. It is the decode rate, which is the number that tells the 3090 from the 5090; prefill and queueing are in time to first token instead.

Both are pointers on `completionResult`, set only when measured. A record and a feed entry omit an absent value. A window bucket skips it, adding to neither the count nor the sum, so a zero count is how a bucket says nothing was measured; no measured value is ever a zero standing in for an absent one. The handler takes a clock, `g.now`, defaulting to `time.Now`, so tests can pin both.

### The metering point

`meterCompletion` stays the single point. `usageRecord` gains `endpoint`, and `completionResult` gains `ttft` and `tps`. From that one call it feeds three things: the instruments, the usage record, and the history described below. The record's field order becomes `key, run, provider, endpoint, model, streaming, usage_reported, [tokens], duration_s, [ttft_s], [tokens_per_s], completion_id, error_type`, with the bracketed fields omitted when unmeasured, following the existing rule for tokens.

`handleChatCompletions` also keeps an in-flight count in an `atomic.Int64` for the snapshot, beside the existing meter, since the meter exists only when metrics are enabled.

### Instruments

`gateway/metrics.go`:

- `requests`, `request.duration`, and both token counters gain an `endpoint` attribute, empty for hosted requests. Prometheus series for local traffic split by endpoint; a query that sums across them is unaffected.
- Two histograms join them, `llm_gateway.request.ttft` (seconds) and `llm_gateway.request.tokens_per_second`, each with `provider`, `endpoint`, and `model`, recorded only when measured.
- `llm_gateway.endpoint.healthy` is declared today and never recorded, although `metrics.md` documents it. It becomes an `Int64ObservableGauge` whose callback reads each catalog endpoint's health, 1 or 0, with the `endpoint` attribute.

## History

Both outputs live in `gateway/`, fed only by `meterCompletion`, the refusal path, and the catalog's transition hook. Neither knows how it is served.

### The window

```go
// gateway/window.go
type window struct {
    mu        sync.Mutex
    now       func() time.Time
    endpoints map[string]*series // local endpoints, by name
    models    map[string]*series // every dispatched model, local and hosted
    refusals  [windowBuckets]refusalBucket
    recent    ring[refusalEvent]    // last 50 refusals: at, reason, model
    health    ring[transitionEvent] // last 100 transitions: at, endpoint, state
}

const (
    windowBucket  = time.Minute
    windowBuckets = 60
)

type bucket struct {
    start            time.Time
    requests, errors int
    durationSum      float64
    ttftN            int
    ttftSum          float64
    tpsN             int
    tpsSum           float64
    usageN           int // completions that reported usage; the token sums cover only these
    promptTokens     int64
    completionTokens int64
}
```

`ring[T]` is a small fixed-capacity generic buffer in `gateway/`, shared by the window and the feed. An hour of one-minute buckets per series, reused in place: a bucket whose `start` is older than the window is reset before it is written. A completion counts as an error when its `error_type` is non-empty. A series whose newest bucket has left the window is dropped, on the next write or read, so a model nobody has asked for in an hour does not linger as an empty series. That is what bounds the number of series without a cap: at most the endpoints in config and the models actually dispatched in the last hour, and a model is dispatched only when the catalog or a hosted list holds it. Refused names never make a series; they go to the refusal buckets by reason and to the ring of recent refusals, which is what lets the owner see that something keeps asking for `qwen3.8-27`. The tokens are the walk-through's "token statistics". They are held like the timing, a count beside each sum: only a completion that reported usage adds to `usageN` and the token sums, so a minute of backends that report nothing reads as zero measured completions rather than zero tokens, and a mixed minute says how many it covers.

### The request feed

```go
// gateway/requestFeed.go
type requestFeed struct {
    mu      sync.Mutex
    boot    string // 8 random hex characters, made at gateway start
    next    uint64 // sequence of the next entry, from 1
    entries ring[feedEntry] // last 1000
}
```

Each entry is what the usage record carries, plus its sequence and its completion time. A position is written `<boot>-<seq>` and is opaque to readers. A read asks for what follows a position, up to a limit, oldest first, and gets back the entries, the position to ask from next time, and whether there was a gap. There is a gap when the position names another boot, because the hub restarted, or when the entry after it has already been dropped; either way the answer starts from the oldest entry held. With no position, the read returns the most recent entries up to the limit. A position that does not parse is a `400`.

## Levels

```go
// keys/level.go
type Level int

const (
    LevelConsumer Level = iota // the zero value: every record not from config is a consumer
    LevelReadOnly
    LevelRoot
)

func ParseLevel(value string) (Level, error) // "", "consumer", "read-only", "root"
```

`EntryConfig` gains `Level string \`dd:"level"\``. `configSource.Load` parses it beside its other entry checks, so an unknown level fails boot through the path config errors already take. `Record` gains `Level`.

Source records cannot carry a level, and nothing has to be built for that. File and HTTP source documents decode strictly since v0.1.7, so a record with a `level` field is an unknown field and the whole contribution is refused. The work is to keep it that way: `wireRecord` does not gain the field, and the tests below make a source record carrying `level: root` fail. Because consumer is the zero value, a record from a source is a consumer without anyone setting it.

With authentication disabled, a request has no record, and the status handlers treat it as read-only.

## The Status Surface

### Wire types

A new package, `status/`, holds the wire types and nothing else. It imports no application package, so the gateway fills it, the `status` command reads it, and the desktop client can later read it without the gateway's dependencies. Every type is bound with `dd`: no `json` tags, field names in `dd`'s snake case, times as RFC 3339, durations as float seconds named `_s`, and an absent measurement as a nil pointer tagged `+omitempty`.

```go
// status/snapshot.go
type Snapshot struct {
    Version   string
    Boot      string
    StartedAt time.Time
    UptimeS   float64 // so a reader need not trust its own clock
    InFlight  int64
    Endpoints []Endpoint
    Models    []Model
    Hosted    []Hosted
}

type Endpoint struct {
    Name         string
    State        string     // "healthy" or "unhealthy"; the harness adds more
    ProbedAt     *time.Time `dd:"probed_at,+omitempty"`
    ProbeS       *float64   `dd:"probe_s,+omitempty"`
    ModelsSource string     // "declared" or "discovered"
    Models       []string
    Mismatch     *Mismatch  `dd:"mismatch,+omitempty"`
}

type Model struct {
    ID       string
    Pool     []string // endpoint names
    Servable bool     // some member is healthy
}

type Hosted struct {
    Provider  string
    State     string     // "available" or "unavailable"
    FetchedAt *time.Time `dd:"fetched_at,+omitempty"`
    Models    int
}
```

```go
// status/window.go
type Window struct {
    BucketS   float64
    Endpoints []Series
    Models    []Series
    Refusals  []RefusalBucket
    Recent    []Refusal
    Health    []Transition
}

type Series struct {
    Name    string
    Buckets []Bucket // oldest first, only buckets inside the window
}

type Bucket struct {
    Start            time.Time
    Requests         int
    Errors           int
    DurationSumS     float64
    TTFTCount        int
    TTFTSumS         float64
    TPSCount         int
    TPSSum           float64
    UsageCount       int
    PromptTokens     int64
    CompletionTokens int64
}
```

```go
// status/requestPage.go
type RequestPage struct {
    Requests []Request
    Next     string
    Gap      bool
}
```

`Request` carries the feed entry's fields. Sums and counts go on the wire rather than means, so a reader can combine buckets correctly. Exact snake-case names for the acronym fields (`TTFTSumS`, `TPSCount`) are pinned by a round-trip test and tagged explicitly where `dd`'s conversion reads badly.

A state is a string and not a boolean so that the harness can add `stopped`, `claimed`, and the rest without changing the type. The client's "what am I" route and the harness's hosts join under the same prefix in their own work orders.

### Routes and gates

`gateway/status.go` maps the catalog, the router's lists, and the history into these types and serves them:

| route | needs | content |
|---|---|---|
| `GET /gateway/v1/snapshot` | read-only | `Snapshot` |
| `GET /gateway/v1/window` | read-only | `Window` |
| `GET /gateway/v1/requests?after=<position>&limit=<n>` | root | `RequestPage`; `limit` defaults to 100, at most 1000 |

They go on the same mux as `/v1`, so the key middleware covers them, and each path gets the `HandleMethodNotAllowed` fallback the others have. Responses are written with `dd.UnbindJSONWriter`. A key below the route's level gets a `403` `permission_error` saying its level does not permit the route. Errors under `/gateway/v1` are `APIError`s through `WriteError`: the surface is not OpenAI-shaped, but one error shape for the whole binary is simpler for every reader, the client's door included.

Nothing in the snapshot or the window is broken down by key, so read-only and root receive the same bodies there and nothing has to be filtered out. The feed, which names keys, is root's alone.

## TLS

One rule, from the spec: anything the binary listens on can be given a certificate and key, and anywhere a URL is accepted the authority to trust can be named.

**Trusting an authority.** `ca_cert` names a PEM file. It is accepted beside every `base_url` the gateway reads: `providers.open_ai`, `providers.anthropic`, `providers.local`, each `providers.local.endpoints[]`, and each HTTP key source, whose strict binding gains the field. The named authority replaces the system's roots for that URL, as `curl --cacert` does. A `ca_cert` on a site reached over zrok or agora is a boot error, since the overlay identifies the far end, and composing the two is nothing the example needs. So are the two places the existing construction gates would drop it unread: a top-level `providers.local.ca_cert` in multi-endpoint mode fails with "move it onto an endpoint", beside the checks for `agora_tunnel`, `zrok_share_token`, and `models` there; and a `ca_cert` on `providers.open_ai` or `providers.anthropic` with no `api_key` fails, as an overlay without one does today, since the provider is never built.

```go
// gateway/tls.go
func NewTrustingClient(caCert string) (*http.Client, error) // nil error and http.DefaultClient for ""
func serverTLSConfig(cert, key string) (*tls.Config, error)
```

The client clones `http.DefaultTransport` and sets `TLSClientConfig.RootCAs`. The CA is a property of the transport, so `overlay-in-the-transport` holds, and nothing above the transport knows it is there. An OpenAI client built this way is the one semantic routing inherits, as it inherits an overlay client today.

**Serving.** A top-level `tls: {cert, key}` applies to the `listen` listener, which `Run` wraps with `tls.NewListener`. It does not apply to the zrok and agora listeners: the overlay encrypts and identifies both ends, and a public share's frontend speaks plain HTTP to the share. `tls` with no local listener opened is a boot error, since it would be silently ignored.

Unreadable or invalid PEM, a cert without a key, or a key without a cert fails boot naming the field.

## The `status` Command

`cmd/llm-gateway/status.go`, the surface's first reader.

```
llm-gateway status [--url http://localhost:8080] [--ca-cert <pem>] [--requests <n>] [--json]
```

The key comes from `LLM_GATEWAY_KEY`, or `--key`, so it need not sit in shell history. The command fetches the snapshot and the window and prints, in lowercase, the hub's version and uptime, the endpoints with their state, last probe, and models, the models with their pool and whether they are servable, a fifteen-minute summary per model of requests, errors, and mean duration, time to first token, and tokens per second, and the recent refusals. `--requests` adds the last *n* feed entries, which needs root. `--json` prints the snapshot and window as the hub sent them. A `403` prints what level the route needs and exits non-zero. It decodes with `dd`'s forgiving bind, so a newer hub's extra fields are ignored.

It reaches the hub by URL. A guest reaching it over zrok runs `zrok2 access private` and points `--url` at that, as the 2026-11-24 handoff anticipated.

## Canon This Meets

- **`openai-front-door`.** `/gateway/v1` is the first client-facing surface with no OpenAI shape. Its errors still go through `APIError` and `WriteError`, and no `/v1` route or body changes. The quality needs the boundary statement the spec asks for, and that edit is Michael's, in terminus-canon. Without it, stage 4's terminus pass will flag the new routes.
- **`deny-not-reroute`.** The `allowed_models` check does not move. `Route` runs after it, and choosing a member of a pool is not model resolution.
- **`failover-network-only`.** `isNetworkError` is unchanged and still the only classification. The pool-exhausted `503` is what happens when the pool runs out; the one attempt at the first member is the documented best-effort rule. The first trial may yet need a ruling here.
- **`overlay-in-the-transport`.** The catalog's client retargets at a member's own `base_url` over that member's own transport, which the quality's boundary calls endpoint selection. `ca_cert` lives on the transport.
- **`explicit-config-fails-loud`.** Every new can't-honor case fails boot: duplicate or empty endpoint names, malformed declarations, unknown levels, bad PEM, `ca_cert` over an overlay or where no transport would read it, and `tls` with no listener. A hosted list that cannot be fetched at boot is not one of them. The provider is wired; the spec's answer is a `503` with its reason on the request path, and the snapshot shows the list unavailable. A reviewer reading that as silent degradation is reading past the spec's own rule.
- **`stream-integrity`.** Unchanged. A refusal and the exhausted-pool `503` both come before SSE headers are written.
- **`df-binding`.** `status/` is `dd` from the start, as the spec's seam census says. Anthropic's native models-list structs follow the `encoding/json` idiom of every other native struct in that provider. Expect terminus to flag them; per-key-metrics deferred the same finding to `providers-wire-layer-onto-dd.md` rather than vetoing it, and that card is still where it belongs.

## Documentation

Each stage updates `docs/current/` for what it lands, and adds its changelog entries under `## Unreleased`.

- **Stage 1.** `multi-endpoint.md` is rewritten around the catalog: declarations and discovery, pools, the pool of one, failover inside a pool, the exhausted-pool `503`, health-check defaults corrected, and the round-robin client section becoming selection by model. `providers.md` "Model Routing": local first, and an unknown name refused, with the prefix rule still standing for hosted names until stage 2. `configuration.md`: `models`, and the new boot errors. `semantic-routing.md` and `zrok.md`: the embedding and classifier models must be in the catalog.
- **Stage 2.** `providers.md`: hosted routing by list, the three refusals, Anthropic's list fetched, and the accepted residual that a local model carrying a hosted model's exact name must be declared, which the hub does not enforce.
- **Stage 3.** `metrics.md`: the `endpoint` attribute, the two histograms, the health gauge as it now behaves, the usage record's new fields and the two timing definitions.
- **Stage 4.** A new `status.md`: the routes, levels, wire shapes, and positions and gaps. `api-keys.md`: levels, config-only, the restart cost of changing a read-only key, and `/metrics` staying exempt as an accepted residual with the reason. `configuration.md`: `level`.
- **Stage 5.** `configuration.md` and `key-sources.md`: `ca_cert` and `tls`. `status.md`: the command. `getting-started.md`: one step showing `llm-gateway status`.

Changelog entries, by stage. Stage 1: FIX, a request for a local model reaches only endpoints that serve it, for completions, streams, embeddings, and the classifier; FEATURE, `models` declarations; CHANGE, a locally served model wins whatever it is called; CHANGE, a name no local endpoint serves and no hosted prefix claims is refused with `404`, so a backend that answers to names it does not list needs a `models` declaration; CHANGE, `/v1/models` lists what the catalog holds; CHANGE, an exhausted pool answers `503` and writes no usage record, where it answered `500`; CHANGE, the single-`base_url` local provider is now health-checked. Stage 2: CHANGE, a hosted provider is sent only the models it lists, Anthropic's list is fetched from Anthropic, and a name nobody lists is refused, folded into stage 1's refusal entry rather than added beside it, since both sit under `## Unreleased`; FIX, the prefix capture of local models. Stage 3: FEATURE, serving endpoint and timing in usage records and metrics; CHANGE, the `endpoint` attribute on request and token metrics; FIX, the health gauge is recorded. Stage 4: FEATURE, the status surface and the read-only level. Stage 5: FEATURE, the TLS settings; FEATURE, `llm-gateway status`.

## Stages

Each stage leaves the tree correct, passes `make test` and `go test -race ./...`, has `unfurl -i` run on every doc it touched, and is brought to Michael after terminus reports it `clean`.

**Stage 1 — the catalog.** Configuration and its boot errors; endpoint model state, the probe that keeps listings, mismatches; pools and per-pool dispatch with `UnavailableError`; the pool of one; the first probe pass at boot; `Catalog.HTTPClient` for embeddings and the classifier; `Router` with the catalog as step one, and for now a name with a hosted prefix keeps today's handling while any other name the catalog lacks is the `not_found` refusal; `/v1/models` from the catalog plus each hosted provider's live list as today. Refusals and the exhausted-pool `503` write no usage record from this stage on; they start being counted in stage 3, when there is a window to count them in. `MultiLocal` and `roundRobinTransport` are deleted. The epic card moves to `building` when this stage starts.

**Stage 2 — hosted lists.** `ModelList`; Anthropic's fetched list replacing the compiled one; `Route`'s second and third steps by list; the `list_unavailable` refusal; `/v1/models` from the held lists. The prefix table is deleted. This is the stage that makes "nothing crosses from local to hosted" hold while the catalog is incomplete.

**Stage 3 — measurement and history.** `Route.Endpoint`; the timing definitions and `g.now`; `meterCompletion` feeding the three outputs; instruments; the window, the feed, refusal counting, the transition hook; the in-flight count. The history is written and not yet readable, which leaves the tree correct.

**Stage 4 — levels and the status surface.** `Level`; the `status` package; the three routes and their gates.

**Stage 5 — TLS, the command, and close-out.** `ca_cert` everywhere a URL is read, `tls` on the listener, the `status` command, and the close-out below.

### Close-out

The hub spec and this work order leave `docs/future/` once stage 5 is accepted. First:

- The harness and client specs link into the hub spec for the transport rule, the endpoint states, the levels, and the wire-type ruling. Those links are repointed at the `docs/current/` pages that now describe the same behavior. Only link targets change; neither spec's content is edited.
- The spec's Deferred items find homes. Endpoint states beyond two are the harness spec's already. Embedding and transcription routes, booting without overlay-dialed backends, a persistent store, and hosted fallback are on the epic card's deferred line already. Pushed status is in the client spec's Deferred. Per-key filtering of `/v1/models` is carded. Catalog aliases and credentials toward local endpoints become `inbox` cards. Elevated keys that reload and `/metrics` authentication become accepted residuals in `api-keys.md`. Telling an inference client its endpoint is dropped, since root reads it from the feed and nothing asks for more.
- `model-name-prefix-routing-captures-local-models.md` was fixed by stage 2. It exists only on this branch, so its deletion is Michael's call at close-out.
- The epic card gets a log stamp for the hub being built. It stays, since the epic continues.

## Tests

Hostile fixtures throughout: where the spec says the hub never does something, the fixture is built so that doing it would fail the test.

**`providers/` — catalog (stage 1).**
- **Selection by model, hostile.** Two endpoints, one serving `a` and one serving `b`, each an `httptest` server that answers `200` to any model and counts requests. A hundred requests for `a`, streamed and not, reach only the first. The same through `Catalog.HTTPClient("a")` for an embedding call and a classifier call.
- **Weights inside a pool.** Two members weighted 1 and 3 receive requests in that proportion; a third endpoint serving another model receives none.
- **Failover.** A member that refuses connections is marked unhealthy and the request completes on the other; a member answering `404` is not retried and its error reaches the caller; a cancelled context fails over nowhere and marks nothing unhealthy.
- **One attempt, then 503.** A pool whose only member is unhealthy gets exactly one attempt; when that fails the dispatch returns `*UnavailableError`, whose rendered message names the model and no endpoint.
- **Declared versus discovered.** A declaration replaces the listing for routing; a discovered endpoint that goes down keeps its last list; one that was down from boot contributes nothing; a mismatch shows both lists and is logged once across repeated identical probes; a declared endpoint down since boot shows no mismatch.
- **Boot.** `NewCatalog` returns with a discovered model already routable; a slow endpoint holds it no longer than the timeout.

**`gateway/` — config and routing (stage 1).**
- **Config table:** omitted `models` discovers and `models: []` fails, through `LoadConfig`; empty and duplicate names fail; an empty id fails; top-level `models` in multi-endpoint mode fails; the single form is a pool named `local`.
- **Local first, hostile.** With OpenAI configured as a stub that fails the test if called, a request for `gpt-oss:20b` held by the catalog is served locally.
- **Unknown name.** A name the catalog lacks and no prefix claims gets `404` from the hub; the counting endpoints receive nothing.
- **`/v1/models`** lists a model whose only endpoint is unhealthy, and makes no request to any endpoint between probes.

**Stage 2.**
- **`ModelList`:** unavailable until the first success, retried while unavailable, last list kept across a failed refresh.
- **Nothing leaves for a name the catalog lacks, hostile.** Catalog empty, OpenAI configured with a list lacking `gpt-oss:20b`, and an OpenAI stub that fails the test if called: the request is refused `404` at the hub. With OpenAI's list unavailable, the same request is a `503` naming OpenAI, and the stub is still never called.
- **The prefix decides nothing.** `claude-nonexistent`, absent from Anthropic's list, is `404`; a name with no hosted prefix that OpenAI lists goes to OpenAI.
- **Local first when the names collide, hostile.** Stage 1's local-first test stops discriminating once the prefix is gone, because OpenAI's list lacks `gpt-oss:20b`. So a name is declared on a local endpoint and also present in OpenAI's list, and the OpenAI stub serves its list but fails the test on any completion call. With the local pool up the request is served locally; with it exhausted the answer is the `503` from the hub and OpenAI is still never called. Both cases run streamed and not.
- **Anthropic's list** against an `httptest` server: two pages followed through `has_more` and `after_id`, the auth and version headers present, items mapped.
- **`/v1/models`:** a local model shadows a hosted one of the same name, and no hosted API is called per request.

**Stage 3.**
- **Endpoint recorded, through failover.** The pool's first member refuses the connection and the second serves; the usage record, the feed entry, and the counters' `endpoint` attribute all name the second, streamed and not. Without the failover, recording the first member picked would pass.
- **Timing, hostile to zero.** With `g.now` stepped, a stream's record carries `ttft_s` and `tokens_per_s` with the defined values. A non-streamed request's record has no `ttft_s` key at all, and neither does its feed entry; a stream with no usage has no `tokens_per_s`. A role-only first chunk does not start the clock.
- **Refusals write no record.** Log capture in JSON mode, as the per-key-metrics tests do with `captureGatewayLogs`: a `404`, a `list_unavailable`, and an exhausted pool each produce no `usage` line and one refusal count of the right reason.
- **Window:** buckets roll over on the stepped clock, the sixty-first minute drops the first, a model with no completions for an hour is gone from the serialized window, and both rings stay at their bounds. A minute holding one completion that reported usage and one that did not serializes `usage_count: 1` with only the first one's tokens.
- **Feed positions:** reading from a position returns only newer entries; a dropped position and a foreign boot each return `gap: true` from the oldest held; no position returns the latest; a malformed one is `400`.
- **Health gauge** reads the catalog through a manual reader.

**Stage 4.**
- **Levels:** `ParseLevel` table; an unknown level in config fails boot; an omitted one is consumer.
- **No level from a source, hostile.** A file source and an HTTP source each serving a record with `level: root` are refused at load. A source record that loads is a consumer.
- **Gates:** consumer gets `403` on all three routes; read-only gets the snapshot and window and `403` on requests; root gets all three; with keys disabled, a caller behaves as read-only.
- **No names below root, hostile.** After traffic from a key named `alice-secret-name`, the serialized snapshot and window contain that string nowhere.
- **The front door does not change, hostile.** A local completion's body contains no `endpoint` field.
- **Wire:** each `status` type round-trips through `dd`, which pins the snake-case names.

**Stage 5.**
- **Trust, hostile.** An endpoint on an `httptest` TLS server is reachable with `ca_cert` naming that server's certificate and unreachable without it, so the setting is what made the difference.
- **Boot errors:** `ca_cert` with a zrok token; a top-level local `ca_cert` in multi-endpoint mode; a hosted `ca_cert` with no `api_key`; `tls` with no listener; unreadable PEM; cert without key.
- **Listener:** a gateway with `tls` answers a request over `https`.
- **`status` command** against an `httptest` hub: renders a snapshot; prints the needed level and exits non-zero on `403`; reaches a TLS hub with `--ca-cert`.

## Additions Beyond the Spec

- **The feed is read from a position here, not in the client's work order.** The client spec lists it under "What the Hub Gains", but it is the feed's own read shape, and building the feed without it would mean rebuilding it. "What am I" and closed shares stay with the client.
- **The first probe pass blocks boot.** The spec does not say when the catalog first fills; a discovered model refused for its first probe interval, and exemplar embedding against an empty catalog, are why it fills before listeners open.
- **Anthropic's list is fetched and the compiled one deleted.** The spec left how it is kept current to this document.
- **The timing definitions,** left to this document by Michael on 2026-12-08.
- **Hosted lists in the snapshot,** so the cause of a `list_unavailable` refusal is visible.
- **Token sums in the window, and a ring of recent refusals,** for the walk-through's token statistics and the owner seeing what keeps being asked for.
- **The health gauge is recorded.** It was declared and documented and never written.
- **`ca_cert` reaches the hosted providers and the HTTP key source.** The rule says anywhere a URL is accepted; the 2026-11-30 entry named endpoints, harnesses, the listener, the command, and the client. Read literally, these are URLs too, and one helper covers them.
- **`tls` applies to the `listen` listener only, `tls` without it fails boot, and `ca_cert` fails boot over an overlay, at the top level of the local block in multi-endpoint mode, and on a hosted provider with no `api_key`.**
- **Endpoint names are required.** The snapshot is keyed by them; `multi-endpoint.md` already says every endpoint has one.
- **Errors under `/gateway/v1` use the `APIError` envelope.**

## Critical Files

| file | change |
|---|---|
| `providers/multiLocal.go` | deleted; replaced by the three below |
| `providers/catalog.go`, `providers/endpoint.go`, `providers/pool.go` | the catalog, endpoint model state, per-pool dispatch, `HTTPClient(model)`, first pass at boot |
| `providers/unavailableError.go` | `UnavailableError` |
| `providers/modelList.go` | held hosted lists |
| `providers/router.go` | `Router`, `Route`, `Refusal`; prefix table deleted in stage 2 |
| `providers/anthropic.go` | `ListModels` fetches and pages; compiled list deleted |
| `gateway/config.go` | `models`, `ca_cert`, `tls`, and the boot errors |
| `gateway/gateway.go` | catalog and router wiring; `resolveRoutingProvider` by model; TLS on the listener |
| `gateway/handler.go` | `Route` and refusals; timing; in-flight count; `/v1/models` from the router; `/gateway/v1` routes on the mux |
| `gateway/usageRecord.go` | `endpoint`, `ttft_s`, `tokens_per_s`; `meterCompletion` feeds the history |
| `gateway/metrics.go` | `endpoint` attribute, two histograms, the observable health gauge |
| `gateway/window.go`, `gateway/requestFeed.go`, `gateway/ring.go` | the history, and the fixed-capacity buffer both use |
| `gateway/status.go` | mapping into `status` types; the three handlers and their gates |
| `gateway/tls.go` | `NewTrustingClient`, `serverTLSConfig` |
| `keys/level.go`, `keys/config.go`, `keys/configSource.go`, `keys/record.go` | `Level`; `level` on config entries only |
| `keys/config.go` (`HTTPSourceConfig`) | `ca_cert` |
| `status/` | new package: wire types |
| `cmd/llm-gateway/status.go`, `cmd/llm-gateway/main.go` | the `status` command |
| `docs/current/` | as listed under Documentation |
| `CHANGELOG.md` | as listed under Documentation |
| `docs/future/roadmap/local-inference.md` | `building` at stage 1; log stamp at close-out |
| `docs/future/local-inference-harness.md`, `local-inference-client.md` | links repointed at close-out |
