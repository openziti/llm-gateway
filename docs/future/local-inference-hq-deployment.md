# Local Inference at HQ: How It Might Be Deployed

*A picture of the [local inference](roadmap/local-inference.md) example on the four hosts at HQ, drawn from the [hub](local-inference-hub.md), [harness](local-inference-harness.md), and [client](local-inference-client.md) specs. It is an aid for looking at the design, not a spec, and nothing here decides anything.*

Three things in it are assumptions:

- **zrok carries everything between machines**, inside HQ as well as from outside. That is the provisional choice, not a settled one. The alternative for the hub-to-host arrows is a URL on the LAN.
- **The hub runs on a machine of its own.** It could as well run on one of the GPU hosts, since none of them sleep.
- **One zrok account owns HQ's side.** The hub and the four hosts are all enabled under it.

## The Deployment

Solid arrows carry inference. Dashed arrows carry status and control. Every arrow that crosses from one machine to another rides a zrok share.

```mermaid
flowchart TB
    subgraph away["away from HQ"]
        subgraph olap["owner's laptop"]
            oasst["assistants<br/>consumer key"]
            odoor["client: local door<br/>127.0.0.1"]
            owin["client: window<br/>root key"]
            oasst --> odoor
        end
        subgraph glap["colleague's laptop"]
            gasst["assistant<br/>their key"]
            gdoor["client: local door<br/>127.0.0.1"]
            gwin["client: window<br/>read-only key"]
            gasst --> gdoor
        end
    end

    door{{"the hub's share<br/>private, closed, persistent"}}

    subgraph hq["HQ"]
        hub["hub<br/>llm-gateway run"]
        subgraph b5090["box-5090"]
            e5090["engine: custom<br/>qwen3.8-27b"]
            h5090["harness"]
        end
        subgraph b3090["box-3090"]
            e3090["engine: vLLM<br/>qwen3.8-27b"]
            h3090["harness"]
        end
        subgraph b4090["box-4090"]
            h4090["harness<br/>GPU idle"]
        end
        subgraph b2080["box-2080ti"]
            e2080["engines: whisper, embeddings<br/>no endpoint"]
            h2080["harness"]
        end
    end

    odoor -->|"/v1"| door
    owin -.->|"/gateway/v1"| door
    gdoor -->|"/v1"| door
    gwin -.->|"/gateway/v1"| door
    door --> hub

    hub -->|"weight 3"| e5090
    hub -->|"weight 1"| e3090
    hub -.-> h5090
    hub -.-> h3090
    hub -.-> h4090
    hub -.-> h2080
    h5090 -.-> e5090
    h3090 -.-> e3090
    h2080 -.-> e2080
```

Reading it from the top: an assistant talks to the client's door on its own machine and carries its own key. The door passes the request to the hub untouched. The hub looks the model up in its catalog and sends the request to a host that has it. Separately, the client's window asks the hub what the lab is doing, and the hub knows because it asks each host's harness every few seconds.

## One GPU Host

Everything on a host runs as user units of one account, which is what lets the harness use `systemctl --user` with no privilege.

```mermaid
flowchart LR
    hub["hub"]
    subgraph box["box-5090, one user account"]
        eshare["zrok share<br/>user unit"]
        engine["qwen-engine.service<br/>127.0.0.1:9000"]
        harness["llm-gateway harness<br/>user unit, serves its own share"]
        gpu[("GPU 0")]
        eshare --> engine
        engine --- gpu
        harness -.->|"systemctl --user start, stop"| engine
        harness -.->|"reads memory and use"| gpu
    end
    hub -->|"inference"| eshare
    hub -.->|"state, and the verbs"| harness
```

The engine listens on loopback only. A zrok share beside it is what puts it on the overlay, and the harness never touches an inference request. The harness serves a share of its own, so the host opens no port on the LAN at all.

`box-3090` looks the same. `box-2080ti` has a harness and two engines with no share in front of them, since the gateway does not route to whisper or embeddings; they show as *running* and can still be stopped, started, and claimed around. `box-4090` has only a harness until an engine is declared for it.

## What Lives in zrok

Every share is private, closed, and persistent, and all of them belong to HQ's account.

| share | how many | served by | dialed by | granted to |
|---|---|---|---|---|
| the hub's door | 1 | the hub | every client | each person's zrok account, by email. The owner's own laptop needs none if it is enabled under HQ's account. |
| a harness | 4, one per host | that host's harness | the hub | nobody. The hub is on the same account. |
| an engine | 2 today, 3 once the 4090 serves something | a zrok share process beside the engine | the hub | nobody |

That is seven shares now. The hub holds an access to six of them, and every laptop holds one access, to the hub's door.

## The Configuration

The hub's keys for endpoints, levels, and TLS are the ones the hub's work order plans. The `harnesses` block and both harness files below follow the harness spec's examples, and their key names are illustrative until that work order is drawn.

```yaml
# hub.yaml
listen: "127.0.0.1:8080"            # optional: for `llm-gateway status` on the hub itself

zrok:
  share:
    enabled: true
    token: "${HUB_SHARE_TOKEN}"     # the door every client dials

api_keys:
  enabled: true
  keys:
    - name: michael
      key: "${MICHAEL_ROOT_KEY}"    # goes in his client, for the window and its controls
      level: root
    - name: michael-assistants
      key: "${MICHAEL_KEY}"         # a consumer key, for his assistants
    - name: colleague
      key: "${COLLEAGUE_KEY}"
      level: read-only
      allowed_models: ["qwen3.8-27b"]

harnesses:
  - name: box-5090
    zrok_share_token: "${BOX_5090_HARNESS_SHARE}"
    token: "${BOX_5090_HARNESS_TOKEN}"
  - name: box-3090
    zrok_share_token: "${BOX_3090_HARNESS_SHARE}"
    token: "${BOX_3090_HARNESS_TOKEN}"
  - name: box-4090
    zrok_share_token: "${BOX_4090_HARNESS_SHARE}"
    token: "${BOX_4090_HARNESS_TOKEN}"
  - name: box-2080ti
    zrok_share_token: "${BOX_2080TI_HARNESS_SHARE}"
    token: "${BOX_2080TI_HARNESS_TOKEN}"

providers:
  local:
    endpoints:
      - name: box-5090
        zrok_share_token: "${BOX_5090_ENGINE_SHARE}"
        weight: 3
        models: ["qwen3.8-27b"]
        harness: box-5090
        engine: qwen
      - name: box-3090
        zrok_share_token: "${BOX_3090_ENGINE_SHARE}"
        models: ["qwen3.8-27b"]
        harness: box-3090
        engine: qwen
```

```yaml
# harness.yaml on box-5090
zrok:
  share:
    enabled: true
    token: "${HARNESS_SHARE_TOKEN}"
token: "${HARNESS_TOKEN}"
engines:
  - name: qwen
    gpus: [0]
    systemd:
      units: ["qwen-engine.service"]
```

```yaml
# harness.yaml on box-2080ti: two engines, neither behind the gateway
zrok:
  share:
    enabled: true
    token: "${HARNESS_SHARE_TOKEN}"
token: "${HARNESS_TOKEN}"
engines:
  - name: whisper
    gpus: [0]
    systemd:
      units: ["whisper.service"]
  - name: embeddings
    gpus: [0]
    systemd:
      units: ["embeddings.service"]
```

A laptop has no file to write. The client's setup page asks for three things: the person's zrok account token if the machine is not yet enabled, the token of the hub's share, and a key. Each assistant is then given the door's address and a key of its own, as it would be for any API.

## Setting It Up

Once, at HQ:

1. Enable zrok on the hub's machine and on each of the four hosts, all under HQ's account.
2. Create the seven shares with `zrok2 create share`, and keep their tokens.
3. On each GPU host, put a zrok share in front of each engine the gateway routes to, and run the harness. Both are user units beside the engine's.
4. Write `hub.yaml` and start the hub.

For each person who is given access:

1. Grant their zrok account on the hub's share: `zrok2 modify share <token> --add-access-grant <email>`.
2. Add a key for them to the hub. A key above consumer level lives in the hub's own config, so adding one means restarting the hub.
3. Send them the share's token and the key.

On their laptop they install the client, paste in what they were sent, and point their assistant at the door.

## A Day With It

```mermaid
sequenceDiagram
    participant A as assistant
    participant C as client on the laptop
    participant H as hub
    participant X as harness, box-5090
    participant E5 as engine, box-5090
    participant E3 as engine, box-3090

    A->>C: completion for qwen3.8-27b, with its key
    C->>H: the same request, over zrok
    H->>E5: routed by the catalog
    E5-->>A: the answer streams back
    Note over C,H: the window shows the request, the host, and the tokens

    Note over C,H: the owner needs the 5090 for something else
    C->>H: claim GPU 0 on box-5090
    H->>X: claim
    H->>H: stop routing to box-5090
    X->>E5: stop the unit
    X-->>H: held

    A->>C: the next completion
    C->>H: the same request
    H->>E3: the pool's other engine
    E3-->>A: the answer streams back

    Note over C,H: later
    C->>H: release
    H->>X: release
    X->>E5: start the unit
    Note over H,E5: loading, then ready, and the pool is two again
```

The owner never opened a terminal on a host. A colleague watching their own window through all of this saw the 5090 show as claimed and since when, saw no name and no note, and noticed nothing in their assistant.

## What the Picture Makes Plain

Drawing it out shows a few things the specs say only in pieces.

- **zrok is in every path, including inside one room.** With this choice, a request from a laptop crosses the overlay twice: laptop to hub, and hub to engine. Control between the hub and a host a metre away depends on the zrok service being reachable. With LAN URLs for the hub-to-host arrows, neither would, and the cost would be certificates or a token crossing the LAN in the clear. This is the decision still marked as open.
- **Each routed engine has a second unit beside it.** The zrok share in front of an engine is a separate process that can be down while the engine is up, and the other way round. What the hub sees when the engine is down behind its share is the first of the two trials the hub's work order lists.
- **The hub talks to zrok seven times as it starts**: once for its own share and once for each of six accesses. A wrong token or an unreachable zrok service stops it starting. A host that is merely down should not, and that is the second trial.
- **There are eleven tokens on the HQ side**, seven for shares and four for harnesses, as well as the keys. All of them sit in files on the hub or the hosts.
- **The owner ends up with two keys.** Root goes in the client, where the controls are. A consumer key goes in the assistants, so everyday inference does not run as root. Nothing forces this, and one key in both places also works.
- **Three kinds of host appear**, and the specs cover each: one with an engine the gateway routes to, one with engines it only watches, and one with a harness and nothing declared yet.

Two details here are not settled. Which zrok command keeps a persistent share's backend running beside an engine was not looked up. And the harness spec lets a GPU with nothing running be claimed, but does not spell out how a harness with no engines declared, like `box-4090`'s, names its GPUs.
