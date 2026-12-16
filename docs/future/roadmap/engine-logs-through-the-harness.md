---
title: engine logs through the harness
state: inbox
created: 2026-12-16
tags: [feature]
source: local-inference harness close-out
---

Let the owner read an engine's recent output through its harness, so that finding out why one failed does not take a login on the host.

## Discussion

The harness reports that an engine is `failed` and passes back systemd's error when a start or stop does not work, but not what the engine itself printed. The desktop client's window would be the natural reader.

It was deferred because it widens what the harness may read on a host. Today that is the state of the declared units and the GPUs' figures. An engine's output can hold anything the engine chooses to print, so who may see it needs deciding along with how it is read.
