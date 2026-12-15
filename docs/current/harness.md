# Local Inference Harness

The harness runs on an inference host. It starts and stops the engines declared in its own config and reports engine state and NVIDIA GPU use. It runs as `llm-gateway harness run <config>` alongside the engines. The inference gateway connects directly to its backends.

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

The harness requires `listen`, an enabled `zrok.share`, or both. With `listen`, add `tls: {cert: /path/to/cert.pem, key: /path/to/key.pem}` to serve HTTPS. Plain HTTP carries the bearer token in cleartext. To serve over a private zrok share, set `zrok.share.enabled: true`. Use a persistent private share and set `zrok.share.token` to its token to keep the same address across restarts. An enabled share without a token is created at startup and gets a new token each time. An enabled public share fails startup.

The bearer `token` is required. The harness expands variables such as `${HARNESS_TOKEN}` in `token`, `state`, and `zrok.share.token` once when it loads the config. `state` also expands a leading `~/` and defaults to the path in the example. The file keeps the last successful start or stop for each engine, including who asked and why, across harness restarts. `grace` defaults to `2m` and is reported as seconds in `grace_s`.

Configuration fields bind strictly. Omitting `gpus` assigns the engine every known GPU on the host. Use `gpus: []` for a CPU-only engine. The host's GPU indices are the ones NVIDIA reports plus any explicitly declared by engines. A typo such as `gpu`, a negative GPU index, a missing or duplicate engine name, or a missing runner or empty unit list fails startup. TLS requires `listen` and a readable certificate and key pair. The harness writes the loaded or empty state file atomically at startup. If it cannot write the file, startup fails with an error naming the configured `state` path.

At startup, systemd must report `LoadState=loaded` for every declared unit. The boot error names the unit and the state it reported. Masking a declared unit stops the harness from starting until the unit is unmasked or its engine is removed from the config. A running harness can still read engine state after a unit is masked.

## Running as a user unit

Install the harness service in `~/.config/systemd/user/` for the same account that owns the engine units. For example, save this as `llm-gateway-harness.service` and adjust the binary, config, and environment-file paths for that account.

```ini
[Unit]
Description=Local inference harness

[Service]
ExecStart=%h/go/bin/llm-gateway harness run %h/.config/llm-gateway/harness.yaml
EnvironmentFile=%h/.config/llm-gateway/harness.env
Restart=on-failure

[Install]
WantedBy=default.target
```

Put `HARNESS_TOKEN` in the environment file and limit its permissions to the account. Run `systemctl --user daemon-reload` and `systemctl --user enable --now llm-gateway-harness.service`. Enable lingering with `loginctl enable-linger "$USER"` on a host where the user manager needs to run without a login session.

The runner uses `systemctl --user` to act on the configured units. It starts them in declaration order and stops them in reverse order, with a two-minute timeout per operation. An engine is `running` if any unit is active, activating, or deactivating. With no live unit it is `failed` if any unit failed, and `stopped` otherwise. The reported `since` comes from systemd, including for engines started by hand.

## GPU reporting

The harness samples `nvidia-smi` every five seconds and serves the latest figures. For each NVIDIA GPU it reports memory used and total in MiB, utilization, and `other_mib`. It attributes a compute process to an engine when its cgroup matches or descends from one of the engine units' cgroups. `other_mib` is total used memory minus attributed engine memory, so it includes driver overhead as well as memory held by other workloads.

If `nvidia-smi` is absent or fails, the harness logs it once and continues reporting engine state. It lists the GPU indices declared by engines with their figures omitted.

## API and local status

The network API requires `Authorization: Bearer <token>` on every route. Request paths name engines from the harness config. The runner uses the configured unit names with fixed commands and passes no request text to a process.

| Route | Response |
|---|---|
| `GET /harness/v1/state` | `200` with `grace_s`, `gpus`, and `engines`. An engine includes its resolved GPU indices, runner state, and `since` and `last_change` when known. |
| `POST /harness/v1/engines/{name}/start` | `204` after starting the engine. |
| `POST /harness/v1/engines/{name}/stop` | `204` after stopping the engine. |

Send a JSON object with `by` and `why` on each start or stop. The harness logs the verb, engine, actor, reason, and outcome to its own log. Errors use the gateway's API error envelope. Missing or incorrect credentials return `401`, an unknown engine returns `404`, and a runner failure returns `500` with the systemd error.

`llm-gateway harness status` reads the same state from `$XDG_RUNTIME_DIR/llm-gateway/harness.sock`. The socket also serves start and stop. It requires no token because it is mode `0600` inside a directory restricted to the account. With `XDG_RUNTIME_DIR` unset, the harness logs that the local socket is disabled and serves on its configured network listeners.
