# Desktop Client

The desktop client makes a lab's models appear on `localhost`. It holds one connection to the lab's gateway, the *hub*, and opens a *local door* that carries `/v1` there and back. An assistant on the same machine is given the door's address and a key, as it would be for any other API, and never learns about overlays.

It is being built in stages, and so far it runs from a terminal with `serve`. There is no tray, window, or setup page yet. It lives in [`desktop/`](../../desktop) as a Go module of its own, so that nothing it needs reaches the gateway's build:

```bash
cd desktop
go build -o llm-gateway-desktop .
./llm-gateway-desktop serve
```

`serve` runs in the foreground until it is interrupted. On the way out it deletes the access it made at zrok.

## Settings

The client reads one file, `llm-gateway-desktop/settings.yaml` in the user's config directory, which is `~/.config` on Linux unless `XDG_CONFIG_HOME` says otherwise. It holds a key, so create it with mode `0600`.

```yaml
hub:
  zrok_share_token: "my-gateway"    # the hub's persistent private share
  key: "sk-gw-..."                  # this client's own key
door:
  port: 8484                        # optional; this is the default
start_at_login: false               # optional; nothing acts on it yet
```

The key is the client's own. The client uses it to ask the hub [what it is](status.md#who-am-i) and never puts it on a request that comes through the door.

To reach the hub over zrok, the machine needs a zrok v2 environment (`zrok2 enable <accountToken>`), and the share has to [grant access](zrok.md#persistent-shares) to its account unless both belong to the same one. For a hub on the same network, name its URL in place of the share's token. With `https`, `ca_cert` can name a certificate authority to trust:

```yaml
hub:
  base_url: "https://hub.lan:8443"
  ca_cert: "/home/me/lab-ca.pem"
  key: "sk-gw-..."
```

Fields bind strictly, so a misspelled one is an error. The file is read again at every check, and a change to `hub` takes effect within about thirty seconds, ending any request in progress on the old connection. `door.port` is read only when the client starts.

## States

The client is always in exactly one state. Apart from being unable to open its door, nothing that goes wrong ends it: it logs the state and keeps trying, and comes back without a restart once the cause is fixed.

| State | Meaning | What to do |
|---|---|---|
| not set up | the settings are missing, incomplete, or cannot be read | fix the file; the log says what is wrong with it |
| no zrok environment | the settings name a share and this machine is not enabled with zrok | run `zrok2 enable` |
| share not found | zrok does not know the share's token | check the token with the hub's owner |
| not granted | the share exists and this zrok account may not access it | ask the hub's owner to grant the account |
| connecting | the first answer is being waited for, or zrok itself cannot be reached | wait, or check the network |
| hub unreachable | the hub does not answer behind its share or URL | check the hub |
| key refused | the hub answers, but not with who the client is; usually it does not accept the key | check the key if the log says the hub answered `401`; otherwise the log has what it answered |
| connected | the hub accepted the key | |

Any answer to the client's question that is not an identity counts as *key refused*, since the hub can plainly be reached; the log has what it answered. A gateway too old to know the question reads that way. The door works in that state, because every request brings a key of its own.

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
