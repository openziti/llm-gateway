# Desktop Client

The desktop client makes a lab's models appear on `localhost`. It holds one connection to the lab's gateway, the *hub*, and opens a *local door* that carries `/v1` there and back. An assistant on the same machine is given the door's address and a key, as it would be for any other API, and never learns about overlays.

It also serves a page, the *window*, where the client is set up and where the lab can be watched and, with a `root` key, controlled.

## Build and run

The client lives in [`desktop/`](../../desktop) as a Go module of its own. The gateway's build and `make test` need neither the page bundle nor native headers.

On Linux, `make desktop` needs Go, npm, a C/C++ toolchain, and the GTK 3 and WebKitGTK 4.1 development headers (`libgtk-3-dev` and `libwebkit2gtk-4.1-dev` on Debian and Ubuntu). Run these from the repository root.

```bash
make desktop
./desktop/llm-gateway-desktop daemon
```

The tray needs an AppIndicator host on Linux. Its icon, tooltip, and disabled state line track the connection. Choose **Open Window** in the tray or run `./desktop/llm-gateway-desktop window` while the daemon is running. Closing the window leaves the local door open. **Quit** closes the tray and both listeners, ends the connection and deletes its zrok access, and closes any open native windows.

To build the page without a native window and run in the foreground, use `serve`.

```bash
make desktop-ui
cd desktop
go build -o llm-gateway-desktop .
./llm-gateway-desktop serve
```

With `-tags no_ui` the client builds without `npm` and without the page. The window's API still answers.

`serve` works without a tray host. Open the window server's address from the log, such as `http://127.0.0.1:40091`, in a browser. The system picks the port at each start. When a daemon is running in a build without the `webview` tag, the `window` command prints its browser address. Interrupt `serve` to stop it and delete its access at zrok.

The Windows client has been cross-compiled without the native window and is unverified on a Windows desktop. A native Windows build uses `make desktop` with a CGO-capable Windows toolchain and the WebView2 runtime. Windows desktop integration and start at login are deferred.

## Desktop launcher and start at login

On Linux, use **Add to my desktop** in the Connection view, or run `llm-gateway-desktop desktop integrate`. The launcher runs `daemon` using the binary's current absolute path. `desktop remove`, or turning off the same switch, removes the launcher and its hicolor icons from the user data directory (`$XDG_DATA_HOME`, default `~/.local/share`). If you move the binary, run integration again to refresh the launcher.

**Start at login** is off by default. Once the client is set up, the Connection switch writes or removes the autostart entry under `$XDG_CONFIG_HOME/autostart` (default `~/.config/autostart`). This switch is independent of the desktop launcher. For a hand-written settings file, the daemon applies `start_at_login` when it starts.

## Setting up

Open the window from the tray, or open the address printed by `serve` in a browser. Until the client is set up, the page asks for:

- **The share token**, from the hub's owner.
- **A key**, from the hub's owner. This one is the client's own; an assistant is given its key separately, and it may be the same one.
- **Your zrok account token**, only when this machine is not enabled with zrok. The client then enables it, as `zrok2 enable` would. The token goes into zrok's own environment, and the client keeps no copy.
- **The address of your own zrok service**, behind a link, only if you run one. If the machine is already enabled on a different service, the page says so and nothing is changed.

The share still has to [grant access](zrok.md#persistent-shares) to your zrok account, unless it belongs to the same one.

Saving writes the settings file below and connects at once. Afterwards, *Change the share token or key* on the Connection view opens the same form, in any state. A field left empty keeps what is saved. The page cannot read the saved share token or key, so it shows neither. For a client set to a hub by URL, the form needs a share token, and saving replaces the URL with it.

## Settings

The client reads one file, `llm-gateway-desktop/settings.yaml` in the user's config directory, which is `~/.config` on Linux unless `XDG_CONFIG_HOME` says otherwise. The window writes it, with mode `0600`. It can also be written by hand, and since it holds a key it wants the same mode.

```yaml
hub:
  zrok_share_token: "my-gateway"    # the hub's persistent private share
  key: "sk-gw-..."                  # this client's own key
door:
  port: 8484                        # optional; this is the default
start_at_login: false               # optional; Linux only
```

The key is the client's own. The client uses it to ask the hub [what it is](status.md#who-am-i) and to fill the window. It never puts it on a request that comes through the door, and never sends it to the page.

For a hub on the same network, name its URL in place of the share's token; the setup page does not offer this. With `https`, `ca_cert` can name a certificate authority to trust:

```yaml
hub:
  base_url: "https://hub.lan:8443"
  ca_cert: "/home/me/lab-ca.pem"
  key: "sk-gw-..."
```

Fields bind strictly, so a misspelled one is an error. The file is read again at every check, and a change to `hub` takes effect within about thirty seconds, ending any request in progress on the old connection. `door.port` is read only when the client starts.

## States

The client is always in exactly one state. It shows the state in the tray and the window, logs it, and keeps trying. It comes back without a restart once the cause is fixed. If the local door cannot open, the client exits and reports the port error.

| State | Meaning | What to do |
|---|---|---|
| not set up | the settings are missing, incomplete, or cannot be read | fill in the setup page, or fix the file; the window and the log say what is wrong with it |
| no zrok environment | the settings name a share and this machine is not enabled with zrok | give the setup page your zrok account token, or run `zrok2 enable` |
| share not found | zrok does not know the share's token | check the token with the hub's owner, and correct it in the window |
| not granted | the share exists and this zrok account may not access it | ask the hub's owner to grant the account |
| connecting | the first answer is being waited for, or zrok itself cannot be reached | wait, or check the network |
| hub unreachable | the hub does not answer behind its share or URL | check the hub |
| key refused | the hub answers, but not with who the client is; usually it does not accept the key | check the key if the hub answered `401`, and correct it in the window; otherwise see what it answered, in the window or the log |
| connected | the hub accepted the key | |

Any answer to the client's question that is not an identity counts as *key refused*, since the hub can plainly be reached. A gateway too old to know the question reads that way. The door works in that state, because every request brings a key of its own.

## The window

What the page shows depends on the [level](api-keys.md#levels) of the client's key:

| Level | Views |
|---|---|
| any | **Connection:** the state and what to do about it, the door's address, the models the key may use, and the last requests through the door |
| `read-only` | and **Lab:** each host with its GPUs, engines, and claims, and each model with who serves it and its last hour |
| `root` | and **Requests:** the hub's request feed and its log of actions; on **Lab**, the controls |

The page decides nothing about access. The hub leaves out what a level may not see and refuses what it may not do, and a refusal is shown on the row it was for, in the hub's words. The views past Connection need the hub, and are gone while it cannot be reached.

With a `root` key an engine can be started and stopped, and a GPU claimed and released, as [over the gateway's API](status.md#control). Claiming first says which engines will stop, and warns when a model would be left with nothing serving it. It takes an optional note, and either lets requests in progress finish, up to the host's grace, or cuts them off.

A `503` after using a control means the connection broke, not that nothing happened. The hub may have acted, and the lab's state shows whether it did.

The page asks for news every two seconds while it is open. Nothing is asked of the hub on its behalf while it is closed.

### Who can reach it

The window has no login. It listens on `127.0.0.1` only, and refuses a request whose `Host` is not its own address or whose `Origin` is not its own page, so no website open in the browser can use it, or show it inside a page.

**Known limit: any program on the machine, and any other account on it, can reach the window and act with the client's key.** With a `root` key, that includes stopping engines and claiming GPUs. The key itself is never shown. The port is different at every start, which is not protection. On a machine that others use, give the client a `read-only` key.

## The local door

The door listens on `127.0.0.1`, on the port in the settings, and that address is not configurable. Give an assistant `http://127.0.0.1:8484/v1` and a key the hub accepts.

It forwards any method under `/v1`, with the path, query, body, and headers as they came, and returns the hub's answer, errors and redirects included. It adds no key: a request without one gets the hub's refusal. Nothing is retried, and there is nowhere else for a request to go.

The door answers for itself in these cases, always with an OpenAI-shaped error:

| Status | Type | When |
|---|---|---|
| `403` | `permission_error` | the request's `Host` is not the door's own loopback address, or it has an `Origin` header that is not the door's own |
| `404` | `not_found_error` | the path is outside `/v1`; the hub's status and control routes are not reachable here |
| `503` | `service_unavailable` | the hub cannot be reached; the message names the state |

The `403` keeps web pages out. A page open in the machine's browser cannot use the door, and the door never sends a CORS header, so assistants that run in a browser are not supported.

A streamed answer is passed on one whole event at a time. If the hub's stream breaks, the door drops the event it had only part of and ends the stream with an error event, as the gateway itself does. An answer that is not a stream has no place for an error once it has begun, so the door cuts the connection and the caller sees an incomplete response.

One copy runs at a time. A second finds the port taken and exits, saying so. So does the only copy if something else has the port, another account's client included, in which case set `door.port`.

## Staying connected

The client asks the hub who it is every thirty seconds, and gives the hub ten to answer. A check that fails at the network replaces the connection and tries again after two seconds, then less often, up to every thirty. A request that fails at the network has the check made at once.

A request that arrives while the hub cannot be reached waits up to five seconds for it to come back. It is then forwarded, or answered `503`.

A laptop that sleeps reconnects when it wakes. The client notices that more time has passed than it was awake for and replaces the connection before forwarding anything else. Setting the system clock forward looks the same and costs one reconnection.

A connection can go silent without closing, when a laptop changes networks for example. A request stuck on one ends when the next check times out, about forty seconds at most, with a `503` or, if a stream had begun, an error event. Requests have no deadline of their own, since a completion can take minutes to produce its first byte.

A client that stays in *connecting* or *hub unreachable* for minutes after a network change, with the hub known to be up, is cleared by restarting it.

## What it keeps at zrok

Every connection over zrok registers an access there. The client remembers each one in `llm-gateway-desktop/runtime/access.yaml`, beside the settings, until zrok has deleted it. If the client is killed, or is offline when it lets one go, it deletes that access the next time it starts or connects.

zrok can answer that an access does not exist when its own lookup has failed. The client then forgets an access that is still there. It does no harm, and `zrok2 delete access <token>` removes it.
