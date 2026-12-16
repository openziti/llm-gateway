# Local Inference: Harness and Control — Work Order

This translates [`local-inference-harness.md`](local-inference-harness.md) into concrete code against this repo, as the hub left it in `e308d4f`. The spec fixes the shape: a small per-host harness that starts and stops only the engines its own config declares and reports its GPUs; claims owned by the host, with a grace period the harness owns and the hub cooperating; engine states joined at the hub from the harness's runner state and the hub's own view of each endpoint; and control offered to a root key on the door the hub already has. This document adds the packages, the mechanisms the spec left open, four stages, and the tests.

It keeps the posture the hub was built under: a prototype aimed at a working example. Where a more defensive mechanism was available and the spec does not need it, it is not here. Where a finding's fix could be a sentence or a mechanism, the sentence wins.

It is grounded in the hub as built, not the hub spec, which the close-out removed. [`status.md`](../current/status.md), [`multi-endpoint.md`](../current/multi-endpoint.md), and [`configuration.md`](../current/configuration.md) describe what it integrates with. Where this work order goes beyond the spec it says so in [Additions Beyond the Spec](#additions-beyond-the-spec).

## The Harness

### Where it lives

A new package, `harness/`, holds the harness: its config, its runner, its GPU sampler, its claims, its HTTP handler, its wire types, and the small client the hub uses to reach it. It imports `providers` for the `APIError` envelope, so the binary keeps one error shape, and nothing else of the application. In particular it does not import `gateway`: the hub imports `harness`, never the reverse.

The harness is a mode of the same binary. `cmd/llm-gateway/harness.go` adds `llm-gateway harness run <config>` and the commands used at the machine. `cmd` builds the harness's listener using `gateway.NewShareFromToken`, `gateway.NewShare`, and `gateway.ServerTLSConfig`, and hands the `harness` package a `net.Listener`. `harness/` reads the `tls` and `zrok` settings in its config and does nothing with them itself.

### Configuration

```yaml
# harness.yaml on box-5090
listen: "10.0.0.50:8090"        # or a zrok share; at least one
tls: {cert: ..., key: ...}      # optional, listen only, as on the hub
zrok:
  share: {enabled: true, token: "${HARNESS_SHARE_TOKEN}"}
token: "${HARNESS_TOKEN}"
grace: 2m                        # a claim's grace; default 2m
state: ~/.local/state/llm-gateway/harness.json   # default shown
engines:
  - name: qwen
    gpus: [0]
    systemd:
      units: ["qwen-engine.service"]
```

```go
// harness/config.go
type Config struct {
    Listen  string
    TLS     *TLSConfig  `dd:"tls"`
    Zrok    *ZrokConfig
    Token   string      `dd:"token,+secret"`
    Grace   *time.Duration
    State   string
    Engines []EngineConfig
}

type EngineConfig struct {
    Name    string
    GPUs    []int          `dd:"gpus"` // nil: every GPU on the host; empty: none
    Systemd *SystemdConfig // the only runner; another kind joins beside it
}
```

The harness config is bound with `dd.Strict()`, unlike the hub's forgiving main config. The reason is `gpus`: omitted means every GPU, so a misspelled `gpu: [0]` under a forgiving bind would silently become "every GPU", and any claim on the host would stop that engine. Strict binding refuses the unknown field instead. `dd` keeps an omitted list nil and `[]` empty, as the hub's `models` relies on.

`token` and `state` expand `${VAR}` once at load; `token` resolving empty is a boot error. `state` also expands a leading `~`.

Boot errors, each directed: no `token`; neither `listen` nor an enabled zrok share; `tls` with no `listen`; an engine with an empty or duplicate name; an engine with no runner block, or with two; a negative GPU index; a declared unit systemd does not know (below), or reports as one it will not start or stop by request (`CanStart=no`, `CanStop=no`); a certificate that cannot be loaded; two engines declaring the same unit, or one engine declaring a unit twice, compared by the `Id` systemd reports, so an alias or a short name counts as the unit it names; a negative `grace`, with `0s` allowed; a `token` that ends in whitespace or contains a control character, which no request could carry; a `state` under another account's `~name`; and a zrok share in public mode, whether the harness would create it or is attaching to it by token. The last is beyond the spec: the harness's API is control, and the same reasoning that makes a hub with harnesses refuse a public share applies to the harness's own. A harness on an ephemeral share gets a new token on every start, which the hub's config cannot follow, so the docs say a persistent share is the one to use.

### The runner

```go
// harness/runner.go
type Runner interface {
    State(ctx context.Context) (RunState, time.Time, error) // and when it entered that state
    Start(ctx context.Context) error
    Stop(ctx context.Context) error
}

type RunState string // "running", "stopped", "failed"
```

`harness/systemdRunner.go` implements it by running `systemctl --user` with fixed arguments: `start`, `stop`, or `show --timestamp=unix -p Id,LoadState,CanStart,CanStop,ActiveState,InactiveExitTimestamp,InactiveEnterTimestamp,ControlGroup`, each followed by one unit name taken from the harness's config. It runs `exec.Command` directly, never a shell, and nothing from a request becomes an argument; a request names an engine, and the engine's units come from config. That is the "names and verbs, never commands" property in code.

An engine's units start in the order listed and stop in reverse. Its state is `running` if any unit's `ActiveState` is `active`, `activating`, or `deactivating`; `failed` if none is and any is `failed`; and `stopped` otherwise. Running wins over failed because an engine with a live process is still using its GPU, and claims, enforcement, and conflicts all act on running engines. Its `since` comes from systemd, so a hand-started engine has a true one as well: for a running engine, the latest `InactiveExitTimestamp` among its live units, and otherwise the latest `InactiveEnterTimestamp`. `InactiveExitTimestamp` is when the current run began, and `ActiveEnterTimestamp` is not: for a unit still `activating`, that one still names the previous run. `--timestamp=unix` is there because systemd otherwise prints local time with a zone abbreviation, which Go does not parse reliably. At boot every declared unit is checked with `show`; a `LoadState` of `not-found` is the boot error the spec names. Start and stop run under a two-minute timeout.

`systemctl --user` needs the account's user manager running, which on a host nobody logs into means lingering (`loginctl enable-linger`). That goes in the docs, not the code.

### GPUs

`harness/gpuSampler.go` runs `nvidia-smi` with fixed arguments every five seconds and keeps the last sample; a state read never waits on it.

```
nvidia-smi --query-gpu=index,uuid,name,memory.used,memory.total,utilization.gpu --format=csv,noheader,nounits
nvidia-smi --query-compute-apps=gpu_uuid,pid,used_memory --format=csv,noheader,nounits
```

Memory held by something other than the declared engines is the GPU's `memory.used` minus the memory of the compute processes that belong to an engine. A process belongs to an engine when its `/proc/<pid>/cgroup` path is the `ControlGroup` systemd reports for one of the engine's units, or lies under it. Subtracting rather than summing the others means the harness never needs to see another account's processes, which it may not be permitted to. The figure includes the driver's own overhead, and the docs say so.

With no `nvidia-smi`, or when it fails, GPUs report nothing and the harness logs once. That is a documented default degrading with a notice, not a boot error. The host's GPUs are then whatever indices its engines declare. With `nvidia-smi`, they are its indices, plus any an engine declares beyond them. A claim names one of the host's GPUs, so a harness with no engines, like `box-4090`'s, can still be claimed against through `nvidia-smi`.

Two things here were checked on the development machine on 2026-12-10: `nvidia-smi` reports per-process memory without root, and a GPU process run by a user unit has that unit's `ControlGroup` as its cgroup path.

### State on the host

The harness keeps one file, at `state`, written whole through a temporary file and a rename and bound with `dd`. It holds the claims, and each engine's last change: when, which verb, by whom, and why. Engine changes are kept because the spec makes them the hook for deferred standby engines, and a harness restart should not lose them. Everything else is read live.

### The API

All routes need `Authorization: Bearer <token>`, compared in constant time, except on the local socket below.

| route | does |
|---|---|
| `GET /harness/v1/state` | the host: GPUs, engines, claims, and the grace |
| `POST /harness/v1/engines/{name}/start` | start an engine; refused while a GPU it occupies is claimed |
| `POST /harness/v1/engines/{name}/stop` | stop an engine now |
| `POST /harness/v1/gpus/{index}/claim` | claim a GPU, with the host's grace or none |
| `POST /harness/v1/gpus/{index}/release` | release it |
| `POST /harness/v1/gpus/{index}/idle` | the hub reporting that named engines on a pending claim's GPU are idle |

Each verb carries `by` and `why`; a claim carries `note` and `grace`, which is `host` or `none`. An unknown engine or GPU is `404`, a verb the claims refuse is `409`, and a runner failure is `500` naming what systemd said. All of them are `APIError`s through `providers.WriteError`.

```go
// harness/state.go
type State struct {
    GraceS  float64
    GPUs    []GPU
    Engines []Engine
    Claims  []Claim
}

type GPU struct {
    Index          int
    UUID, Name     string
    MemoryUsedMiB  *int64   `dd:"memory_used_mib,+omitempty"`
    MemoryTotalMiB *int64   `dd:"memory_total_mib,+omitempty"`
    OtherMiB       *int64   `dd:"other_mib,+omitempty"`
    UtilizationPct *float64 `dd:"utilization_pct,+omitempty"`
}

type Engine struct {
    Name       string
    GPUs       []int   // resolved: an engine that omitted gpus lists every host GPU
    State      string  // "running", "stopped", "claimed", "failed"
    Since      *time.Time `dd:"since,+omitempty"`
    LastChange *Change    `dd:"last_change,+omitempty"`
}

type Claim struct {
    GPU        int
    State      string // "pending" or "held"
    Since      time.Time
    GraceUntil *time.Time `dd:"grace_until,+omitempty"`
    By, Note   string
    Stopped    []string // engines release will start: those this claim stopped, or tried to
    Conflicts  []string // engines running on the GPU while it is held
}
```

These are the harness's own wire types, bound with `dd`, with no `json` tags. `claimed` is any engine on a claim's list that is not running, pending or held, whatever its runner reports: an engine that exits non-zero when told to stop has not failed. One that cannot start on release reads `failed`, since the claim is gone by then. The runner never names a unit on the wire.

The same handler also listens on a Unix socket, `$XDG_RUNTIME_DIR/llm-gateway/harness.sock`, created with mode `0600` inside a directory only the account can enter. The socket needs no token. Being able to open it means being logged in as the account that owns the engines, which is the authority the spec gives a person at the machine. With `XDG_RUNTIME_DIR` unset the socket is not opened and the harness says so once.

### Claims

`harness/claims.go` holds them, guarded by one mutex and saved after every change.

**Claiming.** A claim on a GPU that already has one is refused. Otherwise it is recorded `pending`, with `since` now and `grace_until` now plus the grace. With `grace: none` it is due at once. Engines on that GPU that are not running are not part of the claim.

**Proceeding.** Each running engine on the GPU is stopped at the earlier of two moments: when the hub reports it idle, or when the grace ends. One timer per pending claim covers the second, and each stop is recorded on the claim as it happens. The harness does not know which engines the hub routes to, and does not need to. An engine the hub never reports idle simply waits for the grace, which is the spec's rule for an engine with no endpoint. When every engine that was running has been stopped, the claim is `held`. A claim on a GPU with nothing running is `held` at once and reserves it.

**Holding.** An engine on a held claim's GPU that is running anyway, because it would not stop or because a person started it, is listed in `conflicts`, recomputed on every state read. It is reported and left running. The claim stays held.

**Releasing.** Release starts exactly the engines in `stopped`, records each start, and removes the claim. An engine that fails to start is reported `failed`, and the claim is still released.

**Enforcing.** A start request is refused with `409`, naming the claim, while any GPU the engine occupies has a claim, pending or held. At harness startup the file is read back: a pending claim whose grace has passed proceeds at once, and its timer is re-armed otherwise. Every engine running on a held claim's GPU is stopped. Engines stopped at startup are added to the claim's `stopped` list. That is the reboot case, where systemd brings enabled engines back. Enforcement at startup depends on the harness unit being ordered after the engines' units, and [`harness.md`](../current/harness.md#running-as-a-user-unit) shows how. Between those two points the harness does not police the host.

The deferred multi-GPU case is not handled: a second claim on another GPU of an engine the first claim stopped finds nothing running and records nothing. The spec's Deferred list says so.

### The command at the machine

```
llm-gateway harness status
llm-gateway harness claim <gpu> [--note <text>] [--now]
llm-gateway harness release <gpu>
```

Each talks to the running harness over the local socket and prints what it answers, in lowercase. `by` is the account's username. `--now` is `grace: none`.

## The Hub

### Configuration

```go
// gateway/config.go
type Config struct {
    // ...existing fields...
    Harnesses []HarnessConfig
}

type HarnessConfig struct {
    Name           string
    BaseURL        string
    ZrokShareToken string
    CACert         string `dd:"ca_cert"`
    Token          string
}

type LocalEndpointConfig struct {
    // ...existing fields...
    Harness string
    Engine  string
}
```

`token` and `base_url` expand `${VAR}` as provider fields do. Boot errors, each directed: a harness with an empty or duplicate name; a harness with no token; a harness with both or neither of `base_url` and `zrok_share_token`; `ca_cert` under the rules endpoints already follow (`validateTrust`); an endpoint naming a harness that is not declared; an endpoint with only one of `harness` and `engine`; and an endpoint linked to an engine with no `models`. The single-`base_url` local form takes no `harness` or `engine`; a lab with harnesses names its endpoints.

**A public share with harnesses is refused in `New`, not `LoadConfig`.** The `run` command applies `--zrok` and `--zrok-mode` after loading, so the check sits where the `tls` check already does, after the overrides. It covers a share attached by token as well as one the hub would create: the hub's code assumes a persistent share is private and never asks. `gateway`'s helper from stage 2, which asks zrok for a share's mode (`sdk.GetShareDetail`) and refuses one that is not private, is used here when any harness is configured.

An engine named by an endpoint but unknown to its harness cannot be checked at boot, since the harness may be down. It is reported in the snapshot and logged once when the harness first answers without it, and that endpoint's engine state is `unknown`.

### Reaching a harness

`gateway/harnessSet.go` builds one `harness.Client` per declared harness. Its transport follows the endpoint rule: a zrok access for `zrok_share_token`, created with `newAccess` like any other; `NewTrustingClient` for `ca_cert`; and the default client otherwise. A harness reached over zrok takes no `base_url`. Its client uses `http://harness` as the nominal URL, which the zrok transport ignores, just as a zrok-reached endpoint uses its default.

A poller per harness asks for `/harness/v1/state` every three seconds under a five-second timeout and keeps the last answer. A verb waits longer, up to two and a half minutes, since the harness answers a start or stop only once systemd has. A harness that does not answer is unreachable from that poll until one succeeds. The change is logged once each way, and nothing on the inference path waits on a poll.

### Engine states

The hub joins each engine's harness state with its endpoint, if it has one, and the result is what the snapshot shows:

| harness reports | endpoint | joined state |
|---|---|---|
| unreachable | any | `unknown`; the endpoint shows plain `healthy`/`unhealthy` |
| `failed` / `stopped` / `claimed` | any or none | the same |
| `running` | none | `running` |
| `running` | the hub is draining it, or its GPU has a held claim | `draining` |
| `running` | healthy | `ready` |
| `running` | unhealthy, no healthy probe since the engine's `since` | `loading` |
| `running` | unhealthy, a healthy probe since then | `unresponsive` |

The catalog's `EndpointState` gains `HealthyAt`, the last successful probe, which is what tells `loading` from `unresponsive`. A linked endpoint's state in the snapshot is its engine's joined state, except when that is `unknown`, because its harness cannot be reached or does not know the engine. It then shows plain `healthy` or `unhealthy`, as an unlinked endpoint always does.

While an endpoint's engine is `loading`, each poll asks the catalog to probe it now: `Catalog.ProbeNow(name)` clears its backoff and probes once, asynchronously, at most one at a time per endpoint. So a started engine joins its pool within a poll or two of answering, not after a backoff earned while it was stopped.

Health from an engine's previous run does not carry into the next. When a poll shows a running engine whose `since` is newer than its endpoint's `HealthyAt`, the hub marks that endpoint unhealthy through the catalog's existing health path, which the window records as a transition, and probes it now. The table then gives `loading` with no rule of its own, and the first probe of the new run that succeeds makes it `ready`. Without this, an engine stopped and started again between two probes would read `ready` on the strength of its last run and be routed to while still loading. `since` is the host's clock and `HealthyAt` the hub's, so the hub and its hosts are assumed to keep synchronized time; a host running ahead delays `ready` by about the difference.

### Taking an endpoint out of rotation

```go
// providers/endpoint.go
type Out struct {
    Reason string    // "draining", "stopped", "claimed", "failed"
    Since  time.Time // for "claimed", the claim's since
}

func (c *Catalog) SetOut(endpoint string, out *Out) // nil puts it back
```

An endpoint the hub has set out is skipped by `pool.dispatch` entirely. It gets no request and no best-effort attempt. It also stops counting toward `pool.servable`: a model is servable only when some member is healthy and not out, so a model whose only engine is draining does not show as servable while its requests are refused. The hub sets out a linked endpoint whose engine is draining, stopped, claimed, or failed, and puts it back when its engine is running and not draining. A held claim overrides the runner: while the harness can be reached, every linked endpoint whose engine occupies a held claim's GPU stays out with reason `claimed` and the claim's `since`, even when the engine is running because a person started it or because it would not stop. The harness still lists it in `conflicts` and leaves it running; the hub simply sends it nothing. Its joined state is `draining`, which the spec defines as still running and being sent no new requests. An unreachable harness puts nothing out, so the endpoint falls back to plain health, as the spec says.

**When every member of a pool is out, the dispatch fails fast**, with no attempt, returning an `UnavailableError` whose reason says why. A claim wins over other reasons: "its GPU is claimed since `<RFC 3339>`", using the earliest claim. Otherwise it is "its engine is stopped", "is stopping", or "has failed". It names no host and no person, as the spec requires for a consumer. A pool with some members out and the rest unhealthy keeps the hub's best-effort attempt, at its first member that is not out. The fast-fail `503` is the existing `unavailable` refusal, counted the same way and writing no usage record.

**In-flight requests are counted per endpoint, from the moment an attempt is sent.** `endpoint` gains a count guarded by its existing mutex. Each attempt checks that the member is not out and adds one to its count in the same locked step, and `SetOut` takes the same lock, so no request slips onto an endpoint after the hub has begun draining it. An attempt that fails with a network error takes its count back off before the next member is tried. The answering attempt keeps it until `Route.Done()`, which the handler defers once dispatch returns; a stream counts until the handler has finished with it. Counting only answered requests would miss a non-streamed completion for its whole run, since it answers only when the response is complete, and a stream until its headers arrive. `catalogTransport` takes the count back off inside `RoundTrip`, since it reads the whole body there. `Catalog.InFlight(name)` reads it.

### Cooperating with a claim

When a poll shows a `pending` claim, the hub sets out every linked endpoint whose engine occupies that GPU, with reason `draining`. A coordinator loop in `harnessSet`, ticking once a second, reports engines idle. An engine is reported as soon as all its endpoints are both out and at zero in flight. That is one `POST .../idle` per engine, sent once, and repeated only if the claim is still pending on a later poll. The harness then stops it early. An engine with no endpoint is never reported, so it gets the full grace.

A claim the hub learns of from a poll, made at the machine, follows exactly this path; so does a claim found pending after the hub restarts. The hub holds no claim state: everything above is recomputed from the last poll.

### Control

Four routes join the status surface, each needing `root`:

| route | body | does |
|---|---|---|
| `POST /gateway/v1/hosts/{harness}/engines/{engine}/start` | `why` | asks the harness to start it, then probes its endpoints now |
| `POST /gateway/v1/hosts/{harness}/engines/{engine}/stop` | `why` | drains, then asks the harness to stop it |
| `POST /gateway/v1/hosts/{harness}/gpus/{index}/claim` | `note`, `grace` | asks the harness to claim it |
| `POST /gateway/v1/hosts/{harness}/gpus/{index}/release` | | asks the harness to release it |

`by` is the root key's name. With keys disabled there is no root, and the routes refuse every caller with the existing level message. Bodies are `dd`-bound request types in `status`. A successful verb answers with the host as the next snapshot would show it.

**A plain stop is coordinated by the hub,** as the spec says. The engine's endpoints are set out with `draining`. The coordinator asks the harness to stop it when they reach zero in flight, or when the host's grace has passed, using the grace the harness reports. That keeps one number per host for both kinds of stop. The stop route answers once the drain has begun, not when it ends. A hub restart mid-drain forgets the stop; the engine keeps running and the owner asks again.

**Errors.** A harness or engine or GPU the hub does not know is `404`. A harness that cannot be reached is `503` naming it. A harness's own refusal or failure is passed through with its status and message, so a refused start names the claim. All of them go through `WriteError`.

**The actions log.** Every control action is recorded in a ring of the last 100: when, by whom, the verb, the target, `why` or `note`, and what came of it. `GET /gateway/v1/actions` returns it to `root`. It is in memory and lost on restart, like the window. It covers what went through the hub, which is what the spec means by control. A claim made at the machine is visible to root in the claim itself, with who made it and the note, for as long as it lasts, and is not added here. The harness writes every verb it is given, from the hub or the local socket, to its own log on the host.

### The status surface

The snapshot gains `hosts`:

```go
// status/host.go
type Host struct {
    Name      string
    Reachable bool
    PolledAt  *time.Time `dd:"polled_at,+omitempty"`
    GraceS    *float64   `dd:"grace_s,+omitempty"`
    GPUs      []GPU
    Engines   []Engine
    Claims    []Claim
}
```

`GPU`, `Engine`, and `Claim` mirror the harness's types with the joined engine state, and each engine names its endpoint when it has one. `status.Endpoint` gains `Engine`, `"<harness>/<engine>"`, when linked.

**The snapshot is no longer the same for every level.** A claim's `by` and `note`, and an engine's `last_change`, name people, so they are left out below `root`. They are pointers with `+omitempty`, cleared when the snapshot is built for a lower level. A read-only key sees that a GPU is claimed and since when, and nothing else about it.

The window gains `gpus`, one series per GPU named `<harness>/<index>`, sampled on each successful poll:

```go
type GPUBucket struct {
    Start          time.Time
    Samples        int
    UtilizationSum float64
    MemoryUsedSum  int64 // MiB
    OtherSum       int64 // MiB
}
```

A GPU that reported no figures adds no sample. A series is dropped once its newest bucket leaves the hour, as the others are.

`llm-gateway status` prints the hosts: each one's reachability, its GPUs with memory, use, and the memory held by something else, its engines with their states, and its claims with their age. A root key also sees who claimed and the note.

## Canon This Meets

- **A new invariant with no quality yet: names and verbs, never commands.** The spec calls it what makes the harness safe to install. Nothing from a request reaches a process's arguments except unit names the harness's own config declares, and nothing reaches a shell at all. It is worth a quality in terminus-canon before stage 1's review, so terminus checks it on every stage; that edit is Michael's.
- **`openai-front-door`.** The control routes and `/harness/v1` are gateway-native, with `APIError` errors. The boundary statement owed since 2026-11-24 now has more to cover.
- **`explicit-config-fails-loud`.** Every new can't-honor case fails boot, on both sides, as listed. A missing `nvidia-smi` is a default degrading with a notice, which the quality allows.
- **`failover-network-only`.** Classification is unchanged. Skipping an out member is not failover. The member is known not to be running, and no request is sent to learn it.
- **`overlay-in-the-transport`.** The harness client follows the endpoint rule. The nominal `http://harness` URL for a zrok-reached harness is the same kind of default a zrok-reached endpoint already uses, but the quality's discrimination names synthesized URLs. If terminus reads it that way, an empty `base_url` with a default inside `harness.Client` is the same thing said differently.
- **`stream-integrity`.** A claim's grace can end with a stream in flight. The engine stops, the hub's reader sees the stream break, and the client gets the error event the hub already writes. Nothing new is needed.
- **`clean-layering`.** `harness` must not import `gateway`; `cmd` wires the two.
- **`df-binding`.** The harness's config, state file, and wire types are `dd` from the start. Test backends that encode `providers` structs fall under the standing deferral of 2026-12-09.

## Documentation

- **Stage 1.** A new `docs/current/harness.md`: what the harness is, running it as a user unit with lingering, its config and boot errors, the runner, GPU reporting and what "other" memory includes, the API, and the local socket.
- **Stage 2.** `harness.md` gains claims: the lifecycle, grace, the idle report, enforcement and its edges, conflicts, and the command at the machine.
- **Stage 3.** `configuration.md`: `harnesses`, endpoint `harness` and `engine`, and the public-share refusal. `status.md`: hosts, engine states, the level-dependent fields, and the window's GPUs. `harness.md`: the hub and its hosts are assumed to keep synchronized time. `multi-endpoint.md`: an endpoint out of rotation, failing fast, and prompt probing while loading.
- **Stage 4.** `status.md`: the control routes and the actions log. `api-keys.md`: what `root` adds. `getting-started.md`: one step showing a harness beside an engine.

Changelog entries: stage 1, FEATURE, the harness mode; stage 2, FEATURE, GPU claims at the host; stage 3, FEATURE, hosts and engine states on the status surface, and CHANGE, a pool whose engines are known not to be running answers `503` at once, without a best-effort attempt; stage 4, FEATURE, control from a root key.

## Stages

Each stage leaves the tree correct, passes `make test` and `go test -race ./...`, has `unfurl -i` run on every doc it touched (tables kept out of list items), and is brought to Michael after terminus reports it `clean`.

**Stage 1 — the harness, engines and GPUs.** `harness/` with its config, the systemd runner, the GPU sampler, the state file holding engine changes, the API's `state`, `start`, and `stop`, and the local socket. `llm-gateway harness run` and `harness status`. No claims yet, so a start is never refused.

**Stage 2 — claims at the host.** `claims.go`, the `claim`, `release`, and `idle` routes, enforcement at start and at startup, conflicts, and `harness claim` and `harness release`. A claim works end to end at the machine with no hub at all.

**Stage 3 — the hub reads its hosts.** Hub config and boot errors, `harnessSet` with clients and pollers, joined engine states, `SetOut` and fast-fail, per-endpoint in-flight counts and `Route.Done`, `ProbeNow`, cooperating with a pending claim, the snapshot's hosts and level-dependent fields, the window's GPUs, and `llm-gateway status` showing hosts. After this stage a claim made at the machine plays out exactly as the spec's scenario does.

**Stage 4 — control from the hub, and close-out.** The four control routes, the plain stop's drain, the actions log, and the close-out.

### Close-out

The harness spec and this work order leave `docs/future/` once stage 4 is accepted. First:

- The client spec's opening link to the harness spec is repointed at `docs/current/harness.md`, and its prose mentions of "the harness spec" wait for the client's own planning, as the hub's did.
- The spec's Deferred items find homes. Standby engines, request-started engines, application-triggered claims, memory checks and placement, multi-GPU claims, expiring claims, other runners, non-NVIDIA GPUs, a harness that dials the hub, stronger hub-harness authentication, control of the hub's own state, engine logs, and a restart verb: those still wanted become `inbox` cards or join the epic card's deferred line. Michael picks which at close-out.
- The epic card gets a log stamp for the harness being built.

## Tests

Hostile fixtures throughout: where the spec says the harness or hub never does something, the fixture is built so that doing it would fail the test.

**Stage 1.**
- **Names and verbs, hostile.** The systemd runner is built over a recording `exec` seam. Requests naming an undeclared engine, an engine name that is a declared unit's name, and names carrying `;`, spaces, `..`, and `--` are each `404`, and the recorder sees no call at all. A declared engine's start and stop produce exactly `systemctl --user start <unit>` for its units, in order and in reverse.
- **Config, strict.** `gpu: [0]` is refused at load; omitted `gpus` resolves to every host GPU and `gpus: []` to none; a missing token, no listener, `tls` with no `listen`, a public share, a duplicate engine, and an unknown unit each fail boot.
- **State mapping.** A table from `ActiveState` combinations to engine state, including a failed unit among active ones, which is `running`. A unit still `activating`, whose `ActiveEnterTimestamp` names its previous run, gives a `since` from the current one.
- **GPUs.** Over a fake `nvidia-smi`: a process in an engine's cgroup counts as the engine's, one outside counts as other, and other is used minus the engines'. With `nvidia-smi` absent, the GPUs report nothing and the state read still succeeds.
- **Token.** A wrong or missing token is `401` on every route; the local socket needs none.
- **A live check on this machine, not a test.** It has an NVIDIA GPU and a user manager. Run a harness over a throwaway user unit wrapping `cmd/dummy-model`, never over a unit that already exists, and record what it showed in the journal.

**Stage 2.**
- **Grace, both ways.** With a stepped clock: an engine reported idle stops at once; one never reported stops at the grace; the claim is `held` only when both have stopped. `grace: none` stops both at once.
- **Release restarts exactly what was stopped, hostile.** An engine already stopped when the claim was made is not started on release, nor is one that was entirely failed; the recorder shows starts only for `stopped`.
- **A failed unit does not hide a live one.** A claim on an engine with one active unit and one failed unit stops it, and records it in `stopped`.
- **Enforcement, hostile.** A start of an engine on a claimed GPU, pending or held, is `409` and the recorder sees no start. A second claim on the GPU is `409`. A claim on an idle GPU is `held` at once.
- **Restart.** A harness started over a state file with a held claim stops the running engines on its GPU; with a pending claim past its grace, it proceeds; before its grace, it waits.
- **Conflicts.** An engine running on a held claim's GPU is listed and left running.
- **The command at the machine** claims, shows, and releases over the socket.

**Stage 3.**
- **Config.** An endpoint naming an unknown harness, one with only `engine`, a linked endpoint with no `models`, and a harness with both transports each fail boot; `--zrok-mode public` with a harness configured fails in `New`, and so does a share token that names a public share.
- **Joined states.** The table above, row by row, over a fake harness and stepped probe results. One more case: an endpoint still healthy from an engine's previous run, whose engine reports a newer `since`, is marked unhealthy and reads `loading`; in a pool with another healthy member it gets no request; it turns `ready` only after a probe succeeds.
- **A held claim keeps a running engine out, hostile.** The fake harness reports a held claim and, on the same GPU, a running engine listed in `conflicts`, behind a healthy endpoint whose backend counts requests. Completions for its model receive the `503` naming the claim, the backend receives nothing, and the engine's joined state is `draining`.
- **Fail fast, hostile.** A pool whose only member is set out `claimed` answers `503` naming the model and "claimed since", with no request reaching the member's counting backend and no endpoint or person named. A pool with one member out and one unhealthy still makes its one best-effort attempt at the second. A healthy member set out leaves its model not servable in the snapshot when it is the only member, and servable when another healthy member is in rotation.
- **Inference does not wait on a harness, hostile.** With the harness's server hanging every request, completions through its endpoint keep succeeding within their normal time, and the snapshot shows it unreachable. It also starts from an endpoint already out of rotation, drained for a pending claim: once the harness stops answering, requests flow to that endpoint again.
- **Cooperating.** A pending claim on the fake harness drains the endpoint. While a stream is held open, while a stream is still waiting for its headers, and while a non-streamed completion is still waiting for its response, no idle report is sent; when each finishes, exactly one is. An engine with no endpoint is never reported.
- **The hub holds no claim state.** A new `Gateway` over a fake harness with a held claim shows it and routes around it.
- **No names below root, hostile.** With a claim by `alice-secret-name` carrying the note `secret-note`, and an engine whose last change was made by `bob-secret-name` with the reason `secret-why`, the read-only snapshot contains none of the four strings; the root snapshot contains all four.
- **In flight.** A count is one from the moment an attempt is sent, before any answer; an attempt that fails over to another member leaves the first at zero; a stream's count stays at one until the handler finishes it, and returns to zero on an error mid-stream.

**Stage 4.**
- **Gates.** Read-only and consumer get `403` on all four routes and on `actions`; with keys disabled every caller does.
- **A plain stop drains first.** The stop call reaches the fake harness only after an open stream finishes, or once the reported grace has passed.
- **Refusals pass through.** A start the harness refuses comes back with its `409` and its message naming the claim.
- **Actions.** Each verb leaves one entry, with the key name and the outcome, failures included. A plain stop whose harness call fails after the drain, once the route has already answered, ends with that failure recorded in its entry.

## Additions Beyond the Spec

- **The harness binds its config strictly,** because a misspelled `gpus` would otherwise mean every GPU.
- **The harness refuses a public share for itself,** created or attached by token, and the hub's refusal covers an attached share too. Both came from a terminus review against the canon as extended on 2026-12-15.
- **Other memory is used minus the engines',** so the harness never needs to see other accounts' processes.
- **The local command goes over a Unix socket** with no token, as the account's own authority.
- **Engine changes persist in the state file beside claims.**
- **A pool whose engines are known not to be running fails fast,** and stopped and failed engines take their endpoints out as claimed ones do. The spec names only the claimed case.
- **A plain stop uses the host's grace.**
- **The snapshot's people-naming fields are cleared below root,** which ends the hub's "every level gets the same snapshot".
- **An actions route,** `GET /gateway/v1/actions`, as where root reads the control log.
- **Refused verbs are `409`,** a status `StatusCodeForError` does not produce, written explicitly.
- **The harness spec's mentions of "the hub spec" were reworded** in this arc to point at `docs/current/`, as agreed at the hub's close-out.

## Critical Files

| file | change |
|---|---|
| `harness/config.go` | config, strict binding, boot errors |
| `harness/runner.go`, `harness/systemdRunner.go` | the runner seam and its one implementation |
| `harness/gpuSampler.go` | `nvidia-smi` sampling and cgroup attribution |
| `harness/store.go` | the state file |
| `harness/claims.go` | claims, grace, idle, enforcement, conflicts |
| `harness/server.go` | the API on a listener and on the local socket |
| `harness/state.go` | wire types |
| `harness/client.go` | what the hub and the local command use |
| `cmd/llm-gateway/harness.go` | `harness run`, `status`, `claim`, `release`; listener wiring |
| `gateway/config.go` | `harnesses`, endpoint links, boot errors |
| `gateway/gateway.go` | building `harnessSet`; public-share check in `New` |
| `gateway/tls.go` | the TLS helper is exported as `ServerTLSConfig` for the harness's listener |
| `gateway/harnessSet.go` | clients, pollers, joined states, setting endpoints out, cooperating, plain stops |
| `gateway/control.go` | the four control routes and the actions log |
| `gateway/status.go`, `gateway/window.go` | hosts, level-dependent fields, GPU series |
| `gateway/handler.go` | `defer route.Done()` |
| `providers/endpoint.go`, `providers/pool.go`, `providers/catalog.go` | `Out`, `SetOut`, in-flight counts, fast-fail, `HealthyAt`, `ProbeNow`, `InFlight` |
| `providers/router.go` | `Route.Done` |
| `status/host.go`, `status/window.go`, `status/control.go` | wire types for hosts, GPU series, control requests, actions |
| `cmd/llm-gateway/status.go` | printing hosts |
| `docs/current/` | as listed under Documentation |
| `CHANGELOG.md` | as listed under Documentation |
| `docs/future/roadmap/local-inference.md` | log stamp at close-out |
| `docs/future/local-inference-client.md` | link repointed at close-out |
