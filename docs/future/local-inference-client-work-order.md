# Local Inference: The Desktop Client — Work Order

This translates [`local-inference-client.md`](local-inference-client.md) into concrete code against this repo, as the harness left it in `8438046`. The spec fixes the shape: a tray program with two loopback listeners, a local door that passes `/v1` through to the hub with the caller's own key, and a window's server that relays the hub's status and control with the client's key; eight connection states it sits in rather than exiting; and a window that draws what the hub sends for the key's level. This document adds the layout, the mechanisms the spec left open, four stages, and the tests.

It keeps the epic's posture: a prototype aimed at a working example. Where a finding's fix could be a sentence or a mechanism, the sentence wins.

**The client is built on `dfw` as it stands, without the window cookie.** Michael ruled this on 2026-12-16: the port to `dfx2`, `dfw`'s successor, is expected and brings its own protection for a UI's backend, and before the client is released or publicized either `dfw` is shored up or the port is made. Until then the window's server is protected from web pages and not from other accounts or programs on the same machine. The spec says so, and [The window's server](#the-windows-server) says what stands in.

It is grounded in the hub and harness as built. [`status.md`](../current/status.md) is the surface the client reads, and [`harness.md`](../current/harness.md) and [`api-keys.md`](../current/api-keys.md) the rest. Where this work order goes beyond the spec it says so in [Additions Beyond the Spec](#additions-beyond-the-spec).

## Before Stage 2: Five Trials

The spec lists five things read about and not tried. Stage 1 touches none of them, so they run beside it. Record each outcome in the project journal.

1. **`dfw` against this repo's `df`. Half done.** On 2026-12-16, in a scratch copy, `dfw`'s `tray` and `internal/core` packages passed `go vet` and their tests with `df` moved from v0.3.14 to v1.0.2, and `tray` built with `CGO_ENABLED=0` on Linux. The `webview` package could not be built: the development machine has no GTK 3 or WebKitGTK 4.1 headers. Installing them (`sudo apt install libgtk-3-dev libwebkit2gtk-4.1-dev`) is Michael's, and stage 4 needs it.
2. **What a killed client leaves at zrok.** The implementer tries it on the development machine: create an access with `gateway.NewAccess` to a throwaway private share, kill the process, and look at `zrok2 overview`. Then try `sdk.DeleteAccess` from a new process with only the remembered frontend token and share token, and try it a second time on the registration just deleted, recording what zrok answers for one that is already gone. The connection design in stage 2 assumes that works; if it does not, say so before building on it.
3. **Enabling a machine from the client.** It needs an environment that is not enabled, and it creates one on a zrok account. Tried with Michael: a scratch `HOME`, his account token, the four calls zrok's own `enable` makes, then `zrok2 disable`. Stage 3 builds the setup page's enable step on the outcome.
4. **A zrok access across suspend, resume, and a change of network.** It needs a laptop, so it is Michael's, and today's `llm-gateway` binary can run it: point `providers.local.zrok_share_token` at any share, suspend, wake, and time the first request. Stage 2's reconnect is built to not depend on the answer, by rebuilding the access after any gap.
5. **`dfw` as a tray daemon on Windows.** Michael's, on a Windows machine, with `dfw`'s own tray example. Stage 4's Windows build depends on it.

## Layout

The client is a nested Go module, `desktop/`, with module path `github.com/openziti/llm-gateway/desktop` and a `replace` of the gateway's module to `../`. The gateway's own `go.mod` gains nothing: no `dfw`, no tray library, no webview binding. That is the spec's "neither may leak into the server", held by the module boundary.

```
desktop/
  go.mod
  main.go              llm-gateway-desktop: daemon, serve, window, desktop integrate|remove
  client/              settings, connection, door, window's server; no dfw import
  shell/               the only package that imports dfw
    daemon.go          tray daemon
    window.go          //go:build webview    the webview window
    windowStub.go      //go:build !webview   says the binary was built without a window
  ui/                  the page: react, typescript, vite; embed.go and embedStub.go beside it
```

**Two build tags keep the client's native and frontend needs out of the ordinary gate.** `dfw`'s tray half needs no cgo on Linux or Windows; only its webview does, so the window is one file behind the `webview` tag. The page's built bundle is embedded behind the house `no_ui` tag, as mega does it: `ui/embed.go` embeds `dist` and `ui/embedStub.go` stands in when the tag is set. The root `Makefile`'s `test` runs `go test` and `go vet` inside `desktop/` with `-tags no_ui`, which needs neither native headers nor node, so someone who works only on the gateway installs nothing new. The client has its own targets: `make desktop-test` builds and lints the page and runs the Go tests with it embedded, and `make desktop` builds the real binary, the page embedded and `-tags webview`, on a machine that has the headers; on Windows it adds `-ldflags "-H windowsgui"`. Bare `make` still builds only the gateway.

**The page is built on the house frontend stack:** React, TypeScript, and Vite, with ESLint, built by `npm` into `ui/dist`, which is not committed. mega's `ui/` is the reference for the layout, the scripts, and the embed pair, and the grimoire's `design/web` notes carry the design language. An earlier draft of this work order had a hand-written page with no toolchain; Michael asked why the usual stack would not serve, and there was no good reason: the `no_ui` tag already keeps the toolchain out of the gateway's gate, and this page is the most involved UI in the epic.

**`shell/` is the whole `dfw` surface,** kept small so the port to `dfx2` replaces that package and nothing in `client/`.

`client/` imports the gateway's `providers` (the error envelope and SSE writer), `status` (the "what am I" type), `build` (the version), and `gateway` (`NewAccess`, `NewTrustingClient`). Importing `gateway` links more of the hub than the client uses. That is accepted for the prototype; moving the zrok access into a package of its own is the cleaner cut and is not needed yet.

The binary is `llm-gateway-desktop`, and its `AppID` is `io.openziti.llm-gateway.desktop`.

## What the Hub Gains

Two things, in the gateway's own module. The third thing the spec lists, a request feed read from a position, was built with the hub.

### "What am I"

`GET /gateway/v1/whoami` answers any valid key, a consumer included:

```go
// status/whoAmI.go
type WhoAmI struct {
    Name    string   // the key's name; empty with keys disabled
    Level   string   // "consumer", "read-only", "root"
    Models  []string // every model this key may use, local and hosted
    Version string   // the hub's release version, as build.Version; empty for a developer build
    Hash    string   // the hub's commit, as build.Hash
}
```

`Models` is the router's list, the catalog's models and the held hosted lists, filtered by the key's `allowed_models`. With keys disabled the level is `read-only`, as everywhere on this surface, and every model is listed. `/v1/models` is not filtered here; that card stays as it is.

### Closed shares

`newShare` in `gateway/share.go` asks for `ClosedPermissionMode` in place of open, for public and private shares alike, and passes a list of accounts to grant:

```yaml
zrok:
  share:
    enabled: true
    access_grants: ["colleague@example.com"]
```

A share attached by token is not created by the gateway and is left as it is; `access_grants` beside a `token` is a boot error, since the gateway could not honor it. Nothing turns a share open again. The harness's own share goes through the same function and becomes closed too, which changes nothing for a hub on the same zrok account.

This is the one change for existing deployments, and it takes a changelog CHANGE: a caller reaching an ephemeral gateway share from another zrok account is refused until that account is listed.

## The Client's Core

Everything here is in `desktop/client/`, and none of it knows there is a tray.

### Settings

One file, `{user config dir}/llm-gateway-desktop/settings.yaml`, mode `0600`, bound with `dd` strictly:

```yaml
hub:
  zrok_share_token: "..."      # or, hand-written only: base_url, and ca_cert with https
  key: "..."                   # the client's own key, used for its window
door:
  port: 8484                   # loopback only; the address is not a setting
start_at_login: false
```

A missing or unreadable file is the *not set up* state, not an exit. The zrok account token is never kept here; zrok's own environment holds it.

### Connection

One `connection` owns the transport to the hub and the client's state, which is always one of the spec's eight:

| state | how it is reached |
|---|---|
| not set up | no settings, or they cannot be read |
| no zrok environment | the settings name a share and zrok's environment is not enabled |
| share not found | creating the access was answered `404` |
| not granted | creating the access was answered `401` |
| connecting | an access or a first answer is being waited for |
| hub unreachable | the transport is up and `whoami` fails at the network or times out |
| key refused | `whoami` was answered, with `401` or with anything else that is not an identity |
| connected | `whoami` answered; the level, name, models, and hub version are held |

It runs one loop. It builds the transport, a zrok access through `gateway.NewAccess` or a client from `gateway.NewTrustingClient` for a URL, then asks `whoami` with the client's key, then asks again every 30 seconds. Any failure moves the state and is retried with a backoff from 2 seconds up to 30. What is retried depends on the failure. **The transport is replaced for three reasons only:** it could not be reached, meaning a network error or a timed-out `whoami`; the settings changed; or a sleep was noticed. A `whoami` the hub answers, with `401` or anything else, proves the transport works: the state becomes *key refused* and the next `whoami` is asked on the same transport. The name fits a `401` and misleads for the rest, a `404` from a hub too old to have the route, a `500`, a `502` from a proxy in front of a hub that is down. The behavior is right for all of them, so the state is not split; it carries the hub's actual answer as its detail, and the page shows that. Replacing it there would cancel the requests of assistants whose own keys are fine.

**A transport that has gone quiet is found by the check, not by a deadline on requests.** The clients `gateway.NewAccess` and `NewTrustingClient` build have no request timeout, and a connection can die without closing, as when a laptop changes networks. So each `whoami` carries a ten-second deadline, and one that times out is a failure like any other: the state becomes *hub unreachable* and the transport is replaced. Each transport the connection builds has a context of its own, every request the door or the window's server sends through it carries that context, and replacing the transport cancels it. So a request stuck on the old one ends and is answered with the door's own error, whatever the transport does when it is closed. That matters for a hub reached by URL: closing that client ends only idle connections, and with no `ca_cert` it is Go's shared default client. A door request gets no deadline of its own, since a completion can run for minutes before its first byte. The worst case for a stuck request is therefore the check's interval plus its deadline, about forty seconds. A door request that fails at the network asks for the check at once.

**Sleep is noticed by the wall clock.** A five-second ticker that sees more than fifteen seconds of wall-clock time pass between ticks takes it that the machine slept: the transport is replaced before any request is waited on. The comparison uses wall-clock readings with Go's monotonic part stripped (`time.Now().Round(0)`), because the monotonic clock stops during a suspend on Linux and would measure an hour's sleep as five seconds. A system clock set forward costs one needless rebuild. Rebuilding after every gap is what makes the fourth trial's answer not matter to the design.

**Registrations at zrok are tracked until they are known to be gone.** `{user config dir}/llm-gateway-desktop/runtime/access.yaml` holds a list, one entry per access the client has created and not yet seen deleted, each with the two tokens zrok needs to delete it: the access's own and the share's it was made for. An entry is written when an access is created and removed only when its deletion succeeds. A deletion that fails, as any does while the laptop is offline, leaves its entry in place. The client works through the list at start and again before it creates each new access, so a client that was killed, or that closed an access while offline, cleans up the next time it can reach zrok, and a share token changed in the settings in between does not send the deletion to the wrong share. An entry can outlive its registration: if the deletion succeeds and the client is killed before it removes the entry, and zrok answers an error for a registration already gone, that entry stays and costs one refused request per pass. That is harmless and accepted. The second trial, run on 2026-12-16, showed that zrok answers a deletion of a registration already gone with a `404` that code can recognize, and that a killed client's registration can be deleted later from its two tokens alone, which is what this design rests on. The client drops an entry when its deletion is answered with that `404`, by Michael's ruling of 2026-12-16. zrok's source also answers `404` when its own lookup fails, so now and then this forgets a registration that is still there and leaves one behind at zrok. That is accepted.

`gateway.Access` gains what this needs: accessors for its two tokens, and a function that deletes a registration given them.

### The local door

A listener on `127.0.0.1:<port>`, opened before anything else. Failing to open it is the one thing that ends the process, with an error that says another copy may be running; that is the client's single-instance check.

The door forwards any method under `/v1` to the hub: the path, the query, the body as a stream, and the caller's headers, `Authorization` among them, untouched. It adds no key. Anything outside `/v1` is a `404` from the door. A redirect from the hub is returned to the caller as it came and never followed (`CheckRedirect` returning `http.ErrUseLastResponse`), since following one is a second request the caller did not make, to a path that may not be under `/v1`. The window's relay does the same.

**It refuses two kinds of request, before forwarding.** One whose `Host` is not the door's own loopback address, by name or number, which is what a rebinding attack looks like. And one carrying an `Origin` header that is not the door's own, which is a browser acting for a page from somewhere else. It never sends a CORS header. Both are `403` `permission_error`.

**A request while the hub cannot be reached waits up to five seconds** for the connection to come back, and is then forwarded or answered `503` `service_unavailable` naming the state. *Key refused* does not hold a request back: the door works whenever the hub can be reached.

**It knows a stream from a body, and nothing else.** A response whose `Content-Type` is `text/event-stream` is forwarded one whole event at a time: the door holds what it has read until a blank line ends the event, then writes and flushes it. The hub writes each event whole, so nothing is delayed that a reader would notice. If the hub's stream breaks, the door discards the unfinished event it is holding and writes one error event with `providers.SSEWriter`, as the gateway's own streams end. Passing half an event on and closing it off would hand the reader truncated JSON, and a reader that stops there never sees the error. Any other response is copied as it comes. A request that cannot be sent at all is an ordinary `APIError` through `providers.WriteError`.

**It keeps its own short list:** the last 200 requests, each with when it came, its method and path, the status it was answered with, how it ended, and how long it took. How it ended is one of three things the door knows without reading a body: `completed`; `interrupted`, when the door had to end a stream that broke after its `200`; and `failed`, when the request could not be sent. A status alone would show an interrupted stream as a success.

### The window's server

A second loopback listener, on a port the system picks. It serves the page and a small API:

| route | does |
|---|---|
| `GET /api/state` | the client's own: connection state, level, name, models, hub and client versions, the door's address, the door's recent requests, the settings a page may show |
| `GET /api/hub/snapshot`, `window`, `requests`, `actions` | the hub's answer to the same route under `/gateway/v1`, with the client's key, body and status untouched |
| `POST /api/hub/hosts/...` | the hub's control routes, relayed the same way |
| `POST /api/setup` | the share token, the key, and optionally a zrok account token and a zrok service address |
| `POST /api/settings` | start at login, add to the desktop |

**The relay reshapes nothing.** A hub's `403` reaches the page as a `403` with the hub's message, and a field the client has never heard of passes through.

**Polling needs no bookkeeping about open windows.** The page asks every two seconds while it is open, and the daemon asks the hub when the page asks, holding each answer for one second so two windows cost one request. With no window open nobody asks, and the 30-second `whoami` is the only traffic, which is the spec's slow check.

**In place of the cookie, the two checks the door makes.** The window's server refuses a request whose `Host` is not its own loopback address, and one whose `Origin`, when present, is not its own. That closes it to a page in the user's browser. It does not close it to another account or another program on the same machine, which can reach the port and so act with the client's key. That is the accepted gap of the ruling above. The server's port is not fixed, which is not protection and is not claimed as any.

The client's key never reaches the page, and is never put on a request that came through the door.

### Enabling zrok

The setup route enables the machine when it is not enabled and an account token was given, doing what zrok's own `enable` does: call the service's enable with the token, save the environment, save the identity. A machine already enabled is used as it is. One enabled against a different zrok service than the one asked for is reported, and nothing is changed. The third trial settles the exact calls.

## The Page

Four views in one page, shown by the level `GET /api/state` reports. The page decides nothing about access; a control it shows and the hub refuses is shown refused.

- **Setup**, when *not set up* or *no zrok environment*: the share token, the key, the zrok account token when the machine is not enabled, and a link that reveals the field for a zrok service of one's own. It opens by itself in those two states. In every other state, Connection carries a link, "change the share token or key", that opens the same form, and the advice for *share not found*, and for *key refused* on a `401`, points at it. The form's saved values are never sent to the page: both fields open blank and say a value is saved already and an empty field keeps it. A hub set by URL in a hand-written file is changed in that file.
- **Connection**, always: the state in words, what to do about it (*not granted* names the owner as who to ask; *key refused* says to check the key only when the hub answered `401`, and otherwise shows what the hub answered), the door's address, the models the key may use, and the door's recent requests.
- **Lab**, for read-only and root: hosts with their GPUs and memory, engines and their states, claims with their age, models and whether they are servable, and the last hour's numbers per model. A state the page does not know is shown as the hub named it.
- **Requests and control**, for root: the feed, read from a position, with a line where the hub reports a gap; the actions log; start and stop on each engine's row; and claim and release on each GPU. A claim asks for an optional note and whether to wait out the host's grace, and first says what it will do, read from the snapshot: the engines on that GPU, and any model that would be left with nothing serving it. A model is left with nothing when none of its pool's other endpoints is serving now, meaning in state `ready` or, for an endpoint with no engine, `healthy`. Another member that is stopped, claimed, loading, or unhealthy does not count, so claiming the 5090 while the 3090's engine is already stopped warns that `qwen3.8-27b` will have no engine. That is a warning and nothing more.

When the hub's `version` and the client's own are both release versions and the hub's is newer, the page says so in one line. Both come from `build.Version`, so nothing parses the display string `build.String()` makes, and a developer build on either side is compared with nothing.

## The Shell

`desktop/shell/` is where `dfw` enters.

`llm-gateway-desktop daemon` runs `tray.Daemon`. Its `Listen` hands `dfw` the window's server; the door and the connection are started beside it. The tray's menu is fixed at start, as `dfw` requires: one disabled line carrying the state, then `dfw`'s own Open Window and Quit. The connection's state changes the icon, the tooltip, and that line through `tray.Control`. Open Window runs the same binary's `window` subcommand with `tray.SpawnSelf`.

`llm-gateway-desktop window` runs `webview.Window`, and exists only in a binary built with the `webview` tag. Without the tag it prints that this build has no window and gives the window server's address to open in a browser, which the two checks allow since the page is served from that address.

`llm-gateway-desktop serve` runs the door, the connection, and the window's server with no tray, in the foreground. It is what the tests and the trials drive, and what someone runs on a machine with no tray.

`desktop integrate` and `desktop remove` follow the house practice read from mega: a desktop entry and hicolor icons under the XDG data home, removed exactly. Start at login is an autostart entry in the XDG config home, written and removed by the setting. Both are Linux. **On Windows, the client builds and runs and both of these answer that they are not built yet.** The spec left Windows integration to this document; what it takes is not known until the fifth trial has been run, so it is carded at close-out and not guessed at here.

## Canon This Meets

- **No project-local quality covers `desktop/`.** The general Go conventions do. Before stage 2's review, `desktop/**` wants adding to `openai-front-door`, for the door's errors, and to `stream-integrity`, for how the door ends a broken stream. Those edits are Michael's, in terminus-canon.
- **`explicit-config-fails-loud` does not bind the client,** and should not be given `desktop/**`. The client's rule is the opposite one, by Michael's ruling of 2026-11-25: it stays up and shows the problem, and only its own door failing to open ends it.
- **`openai-front-door`.** The door's own errors are `APIError`s through `WriteError` and it re-declares no wire type. The window's server is a third gateway-native surface, with the same error shape.
- **`stream-integrity`.** The door forwards whole events only, and ends a broken stream with an error event.
- **`overlay-in-the-transport`.** The hub's share is in the connection's transport. A hand-written `base_url` is a URL the operator wrote, not one made up for a share.
- **`df-binding`.** The settings file and the window server's own bodies are `dd`. The door and the relay copy bytes and bind nothing.
- **`clean-layering`.** `client/` imports no `dfw`; `shell/` imports `client/`, never the reverse.

## Documentation

- **Stage 1.** `status.md`: `whoami`. `zrok.md` and `configuration.md`: closed shares and `access_grants`; `zrok.md` still names zrok v1 commands and is brought up to v2 in the same pass.
- **Stage 2.** A new `docs/current/desktop-client.md`: what it is, the settings file, the states, the door and what it refuses, reconnecting, and `serve`.
- **Stage 3.** `desktop-client.md`: setup, what each level sees, control, and the same-machine gap stated plainly as a known limit.
- **Stage 4.** `desktop-client.md`: building with and without the window, the tray, desktop integration, start at login, and Windows as it stands. `getting-started.md`: a step for the client. `README.md`: the client.

Changelog entries: stage 1, FEATURE, `whoami`, and CHANGE, closed shares; stages 2 to 4, one FEATURE for the desktop client, written in stage 2 and extended.

## Stages

Each stage leaves the tree correct, passes `make test`, and `go test -race ./...` in both modules (with `-tags no_ui` inside `desktop/`), and from stage 3 on `make desktop-test`, has `unfurl -i` run on every doc it touched (tables kept out of list items), and is brought to Michael after terminus reports it `clean`.

**Stage 1 — what the hub gains.** `whoami` and closed shares, in the gateway's module. Nothing of the client exists yet.

**Stage 2 — the client's core.** The nested module, settings, the connection and its states, reconnecting, the registration cleanup, the door, and `serve`. After this stage an assistant on the same machine reaches the lab through the door, over zrok, with nothing else running.

**Stage 3 — the window's server and the page.** The API and relay, the two checks, setup and enabling zrok, the `ui/` project with its embed pair, and the four views. Opened in an ordinary browser, the page already does everything; there is no native window yet.

**Stage 4 — the shell, and close-out.** The tray daemon, the window behind its tag, desktop integration and start at login on Linux, the Windows build, `make desktop`, and the close-out.

### Close-out

The client spec and this work order leave `docs/future/` once stage 4 is accepted. First:

- `local-inference-hq-deployment.md` links to the client spec in its opening line; that link is repointed at `docs/current/desktop-client.md`.
- `gateway-created-zrok-shares-are-open.md` was realized by stage 1 and is deleted.
- The spec's Deferred items find homes, proposed to Michael and placed on his picks, as at the harness's close-out. Two are new with this work order and become cards whatever else is picked: protecting the window's server from the same machine, by shoring up `dfw` or porting to `dfx2`, which gates release; and Windows desktop integration.
- The epic card gets a log stamp. With the client built, the walk-through on the card is the next thing to run, on the lab.

## Tests

Hostile fixtures throughout: where the spec says the client never does something, the fixture is built so that doing it would fail the test.

**Stage 1.**
- **`whoami`:** a consumer key gets its name, level, the hub's version and hash as separate fields, and only the models its restrictions allow, local and hosted; with keys disabled the level is `read-only`; a missing key is `401`.
- **Closed shares, hostile:** over the fake share ops, every share the gateway creates is requested closed, public and private, with the configured grants; `access_grants` beside a `token` fails boot; a share attached by token makes no create request at all.

**Stage 2.**
- **The door adds no key, hostile.** The client holds a key the fake hub would accept. A request through the door with no `Authorization` reaches the hub with none and gets the hub's `401`; one with its own key reaches the hub with exactly that key. The client's key never appears on a door request.
- **Only `/v1`.** `/gateway/v1/snapshot` and `/metrics` through the door are `404` and the hub sees nothing.
- **Redirects are not followed, hostile.** The fake hub answers a `/v1` request with a redirect to `/gateway/v1/snapshot`. The caller gets the redirect, status and `Location` unchanged, and the hub sees exactly one request.
- **Refusals.** A request with a foreign `Host`, and one with a foreign `Origin`, are `403` and the hub sees nothing; no response carries a CORS header.
- **The door's list says how a request ended:** a stream the door had to end is `interrupted` beside its `200`, one that could not be sent is `failed`, and a finished one is `completed`.
- **A broken stream ends with an error event, hostile.** The fake hub sends two events and half a third, then drops the connection. Read with the gateway's own OpenAI stream reader, the door's output is the two events and then the error; no part of the third reaches the reader.
- **Waiting.** With the hub down, a request is answered `503` naming the state after five seconds on a stepped clock; when the hub returns after two, it is served. In *key refused* it is forwarded at once, and a valid caller's completion that runs across several refused `whoami` checks is not interrupted.
- **States.** A table over a fake zrok and a fake hub reaches each of the eight states and leaves it when the cause is fixed, without a restart.
- **Sleep.** A wall clock stepped by a minute, while monotonic time moves by five seconds, closes the access and builds a new one before the next request is forwarded. A detector that subtracts two `time.Now()` values fails this.
- **A transport that stops answering without closing, hostile.** The fake hub accepts a connection and then holds it silent. On a stepped clock the `whoami` times out at ten seconds, the state becomes *hub unreachable*, the transport is rebuilt, and a door request that was stuck on the old one ends with the door's `503`. The same holds through the real `NewTrustingClient`, with a `ca_cert` and without one. A streamed completion still delivering events past that deadline on a healthy transport is not cut.
- **Registrations are cleaned up when they can be, hostile.** An entry left by a killed client is deleted before a new access is made. With the share token in the settings changed since, the deletion is sent with the entry's own share token, not the new one. A deletion that fails leaves its entry, a new access is still created beside it, and the entry is deleted on a later pass. A deletion answered `404` drops its entry.
- **The door failing to open ends the process;** nothing else on the list does.
- **A live check on this machine:** a hub with `cmd/dummy-model` behind it on a throwaway private share, `serve` pointed at the share, a streamed completion through the door, and the hub killed mid-stream. Delete the share afterwards.

**Stage 3.**
- **The key stays in the daemon, hostile.** With the client's key set to a marker string, no response from the window's server contains it, `GET /api/state` included.
- **The relay reshapes nothing.** A hub body with an unknown field and an unknown engine state arrives byte for byte; a hub `403` arrives as a `403` with the hub's message.
- **The two checks.** A foreign `Host` and a foreign `Origin` are refused on every route, the control routes included; the page's own requests pass.
- **One hub request for two windows** inside the one-second hold; none at all with no page asking.
- **Setup:** writing the settings file `0600` moves the client out of *not set up* without a restart; a machine enabled on another zrok service is reported and left alone.
- **A control the hub refuses is shown refused:** with a read-only key, a claim posted to the window's server by hand comes back with the hub's `403`.
- **A live check:** the page opened in a browser against the stage 2 setup, with a root key and a read-only key in turn. With two endpoints serving one model and one of them stopped, the claim preview for the other warns that the model will be left with nothing.

**Stage 4.**
- **The gateway's gate needs nothing new:** with `-tags no_ui`, `go build`, `go vet`, and `go test` pass in `desktop/` with `CGO_ENABLED=0` and with no `ui/dist` present.
- **Desktop integration** writes exactly the files it later removes, under a scratch XDG home.
- **A live check, with Michael,** since it puts a tray icon and a window on his desktop: the tray shows each state as the hub is stopped and started, the window opens and closes without stopping the door, and Quit stops everything.

## Additions Beyond the Spec

- **No window cookie,** by Michael's ruling of 2026-12-16, with the door's two checks on the window's server in its place and the same-machine gap accepted until `dfw` is shored up or the client moves to `dfx2`.
- **A nested module with two build tags,** `webview` and `no_ui`, as how the client's build is kept out of the gateway's.
- **The page on the house frontend stack,** behind the `no_ui` tag.
- **`serve`,** a mode with no tray.
- **Polling driven by the page,** in place of tracking open windows.
- **Sleep noticed by a jump in the clock,** and the access rebuilt after any gap.
- **Registrations tracked in a list until their deletion succeeds.**
- **`access_grants` beside a share token is a boot error.**
- **Windows builds and runs, without desktop integration or start at login.**

## Critical Files

| file | change |
|---|---|
| `status/whoAmI.go`, `gateway/status.go` | the `whoami` type and route |
| `gateway/share.go`, `gateway/config.go` | closed shares, `access_grants`, the boot error |
| `gateway/access.go` | accessors for an access's two tokens; delete a registration by its tokens |
| `desktop/go.mod`, `desktop/main.go` | the nested module and the binary's subcommands |
| `desktop/client/settings.go` | the settings file |
| `desktop/client/connection.go` | transport, the eight states, reconnect, sleep, registration cleanup |
| `desktop/client/door.go` | the local door |
| `desktop/client/windowServer.go` | the API, the relay, the two checks |
| `desktop/client/zrokEnable.go` | enabling a machine |
| `desktop/ui/` | the page, `embed.go`, `embedStub.go` |
| `desktop/shell/daemon.go`, `window.go`, `windowStub.go` | the tray daemon and the window |
| `desktop/shell/desktopEntry.go` | integrate, remove, start at login |
| `Makefile` | `test` covers `desktop/` with `-tags no_ui`; `make desktop-test`; `make desktop` |
| `docs/current/desktop-client.md`, and the pages listed under Documentation | new and updated docs |
| `CHANGELOG.md` | as listed under Documentation |
| `docs/future/roadmap/local-inference.md` | log stamp at close-out |
| `docs/future/roadmap/gateway-created-zrok-shares-are-open.md` | deleted at close-out |
