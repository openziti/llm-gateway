# Local Inference Harness

The harness runs on an inference host. It starts and stops the engines declared in its own config, reports engine state and NVIDIA GPU use, and keeps inference off a GPU that has been claimed for something else. It runs as `llm-gateway harness run <config>` alongside the engines. The inference gateway connects directly to its backends, and [asks the harness](configuration.md#inference-hosts) what state they are in.

## Configuration

```yaml
listen: "10.0.0.50:8090"
token: "${HARNESS_TOKEN}"
state: ~/.local/state/llm-gateway/harness.json
engines:
  - name: qwen
    gpus: [0]
    systemd:
      units: [qwen-engine.service]
```

The harness requires `listen`, an enabled `zrok.share`, or both. With `listen`, add `tls: {cert: /path/to/cert.pem, key: /path/to/key.pem}` to serve HTTPS. Plain HTTP carries the bearer token in cleartext. To serve over a private zrok share, set `zrok.share.enabled: true`. Use a persistent private share and set `zrok.share.token` to its token to keep the same address across restarts. An enabled share without a token is created at startup and gets a new token each time. It is [closed](zrok.md#ephemeral-shares), so only a hub on the same zrok account can reach it; for a hub on another account, use a persistent share that grants it access. An enabled public share fails startup. With a token, the harness asks zrok for the share's mode before serving on it, and fails startup if the share is not private or its mode cannot be read.

The bearer `token` is required. The harness expands variables such as `${HARNESS_TOKEN}` in `token`, `state`, and `zrok.share.token` once when it loads the config. `state` also expands a leading `~/` and defaults to the path in the example. The file keeps the host's [claims](#claims) and the last successful start or stop for each engine, including who asked and why, across harness restarts. `grace` is how long a claim waits before it stops engines. It defaults to `2m` and is reported as seconds in `grace_s`.

Configuration fields bind strictly. Omitting `gpus` assigns the engine every known GPU on the host. Use `gpus: []` for a CPU-only engine. The host's GPU indices are the ones NVIDIA reports plus any explicitly declared by engines. A typo such as `gpu`, a negative GPU index, a missing or duplicate engine name, or a missing runner or empty unit list fails startup. So does a systemd unit declared by two engines, or listed twice in one, compared by the name systemd gives the unit, so that an alias counts as the unit it names; a negative `grace`, though `0s` is allowed and gives every claim no grace; a `token` that ends in whitespace or contains a control character, which no request could carry; and a `state` path in another account's home, such as `~other/`. TLS requires `listen` and a readable certificate and key pair. The harness writes the loaded or empty state file atomically at startup. If it cannot write the file, startup fails with an error naming the configured `state` path.

At startup, systemd must report `LoadState=loaded` for every declared unit. The boot error names the unit and the state it reported. A unit that systemd will not start or stop by request, such as one with `RefuseManualStart=yes` or `RefuseManualStop=yes`, fails startup too. Masking a declared unit stops the harness from starting until the unit is unmasked or its engine is removed from the config. A running harness can still read engine state after a unit is masked.

## Running as a user unit

Install the harness service in `~/.config/systemd/user/` for the same account that owns the engine units. For example, save this as `llm-gateway-harness.service` and adjust the binary, config, and environment-file paths for that account.

```ini
[Unit]
Description=Local inference harness
After=qwen-engine.service

[Service]
ExecStart=%h/go/bin/llm-gateway harness run %h/.config/llm-gateway/harness.yaml
EnvironmentFile=%h/.config/llm-gateway/harness.env
Restart=on-failure

[Install]
WantedBy=default.target
```

Put `HARNESS_TOKEN` in the environment file and limit its permissions to the account. Run `systemctl --user daemon-reload` and `systemctl --user enable --now llm-gateway-harness.service`. Enable lingering with `loginctl enable-linger "$USER"` on a host where the user manager needs to run without a login session.

Keep the clocks of the gateway and its inference hosts synchronized. The gateway compares the time an engine started, by the host's clock, with the time its endpoint last answered, by its own. A host whose clock runs ahead delays its engines becoming `ready` by about the difference, and one running behind can let health from before a restart pass for the new run's.

List every enabled engine unit in `After=`. A claim is enforced once, when the harness starts, so after a reboot the harness has to start after the engines systemd brings back. An engine that comes up later on a claimed GPU is left running, and `harness status` shows it under the claim as `still running`. Stop it by hand with `systemctl --user stop`, or release the claim.

`After=` makes the harness wait until each listed engine has finished starting. That is immediate for an ordinary unit. For one that reports ready only once its model is loaded (`Type=notify`), it is as long as the load, and the harness answers nothing until then.

The runner uses `systemctl --user` to act on the configured units. It starts them in declaration order and stops them in reverse order, with a two-minute timeout per operation. An engine is `running` if any unit is active, activating, or deactivating. With no live unit it is `failed` if any unit failed, and `stopped` otherwise. The reported `since` comes from systemd, including for engines started by hand.

## GPU reporting

The harness samples `nvidia-smi` every five seconds and serves the latest figures. For each NVIDIA GPU it reports memory used and total in MiB, utilization, and `other_mib`. It attributes a compute process to an engine when its cgroup matches or descends from one of the engine units' cgroups. `other_mib` is total used memory minus attributed engine memory, so it includes driver overhead as well as memory held by other workloads.

If `nvidia-smi` is absent or fails, the harness logs it once and continues reporting engine state. It lists the GPU indices declared by engines with their figures omitted.

## Claims

A claim keeps inference off a GPU until it is released. The harness owns it: it is stored in the state file, and it holds with no gateway involved.

```
llm-gateway harness claim 0 --note "rendering"
llm-gateway harness release 0
```

Both commands, and `llm-gateway harness status`, talk to the running harness over its local socket and print the host's state as it answered. The claim is made in the name of the account that runs the command. `--now` claims with no grace and waits until the claim is held.

A claim starts `pending`, with the host's `grace` running. Each engine running on the GPU is stopped when the grace ends, or sooner if a gateway reports that the engine is idle. A gateway [configured with this harness](configuration.md#inference-hosts) sees the claim within a few seconds, stops sending requests to the engines on that GPU, and reports each one once its requests have finished. It never reports an engine it has no endpoint for, because it can't see who is using it, so that engine gets the whole grace. With no gateway, every engine does. A request still in flight when the grace ends is cut. Once every engine that was running has been stopped, the claim is `held`. A claim on a GPU with nothing running is `held` at once.

With a grace, the command returns as soon as the claim is made, so check `harness status` for `held` before relying on the GPU being free. With `--now` it waits for up to two and a half minutes and prints the claim as it then stands. It exits zero only when the claim is held and no declared engine is still running on the GPU, and otherwise names the engine, so a script can rely on it:

```
llm-gateway harness claim 0 --now && start-my-app
```

If the claim is not held in time, or an engine would not stop, the claim stays in place. Release it if you don't go on to use the GPU.

While the claim is pending or held, a request to start any engine that occupies the GPU is refused, and so is a second claim on it. An engine the claim stopped is reported as `claimed`, even if it exited with an error when it was told to stop.

Release starts the engines in the claim's `stopped` list and no others. An engine that was already stopped or failed when the claim was made stays that way, and so does one that was stopped by request during the grace. An engine that will not start is reported as `failed`, and the claim is released all the same. A claim can be released during its grace. An engine that also occupies another claimed GPU is left stopped, and has to be started by hand once both are released.

An engine is added to `stopped` just before it is stopped, so that a harness that dies part way still restarts it on release. An engine that would not stop is therefore listed there too, and release sends it a start, which changes nothing if it is still fully running. `harness status` prints the list as `restarts on release`.

### Where a claim is enforced

The harness enforces a claim when it is asked to start an engine, and when the harness itself starts. At startup it stops every engine running on a held claim's GPU and adds it to the claim's `stopped` list, so release starts it. To keep an engine off across a reboot, disable its unit in systemd, since an enabled one that comes back while the GPU is claimed is started again at release. A pending claim waits out what is left of its grace, or proceeds at once if the grace has passed.

In between, the harness does not police the host. An engine that a person starts by hand on a claimed GPU, or that would not stop, is listed in the claim's `conflicts` and left running. The claim stays held, and the GPU is not actually free.

## API and local status

The network API requires `Authorization: Bearer <token>` on every route. Request paths name engines from the harness config. The runner uses the configured unit names with fixed commands and passes no request text to a process.

| Route | Response |
|---|---|
| `GET /harness/v1/state` | `200` with `grace_s`, `gpus`, `engines`, and `claims`. An engine includes its resolved GPU indices, runner state, and `since` and `last_change` when known. |
| `POST /harness/v1/engines/{name}/start` | `204` after starting the engine. `409` while a GPU it occupies is claimed. |
| `POST /harness/v1/engines/{name}/stop` | `204` after stopping the engine. |
| `POST /harness/v1/gpus/{index}/claim` | `200` with the host's state once the claim is recorded. `409` if the GPU is already claimed. |
| `POST /harness/v1/gpus/{index}/release` | `200` with the host's state once the claim's engines were started and the claim removed. `409` if there is no claim. |
| `POST /harness/v1/gpus/{index}/idle` | `204`. The named engines are stopped ahead of the grace. `409` if the GPU has no pending claim. |

Send a JSON object with each verb. Start, stop, and release take `by` and `why`. Idle takes those and `engines`, a list of engine names. A claim takes `by`, `note`, and `grace`, which is `host` for the host's grace, the default, or `none`. Each claim in the state has its `gpu`, `state`, `since`, `by`, `note`, `stopped`, and `conflicts`, and `grace_until` while it is pending.

The harness logs every verb to its own log, with who asked, why, and the outcome, along with each engine a claim stops or a release starts. Errors use the gateway's API error envelope. Missing or incorrect credentials return `401`, an unknown engine or GPU returns `404`, a verb that the claims refuse returns `409` naming the claim, and a runner failure returns `500` with the systemd error.

`llm-gateway harness status` reads the same state from `$XDG_RUNTIME_DIR/llm-gateway/harness.sock`. The socket serves every route above. It requires no token because it is mode `0600` inside a directory restricted to the account. With `XDG_RUNTIME_DIR` unset, the harness logs that the local socket is disabled and serves on its configured network listeners.
