---
title: gpu claims when an engine spans several gpus
state: inbox
created: 2026-12-16
tags: [defect]
source: local-inference harness close-out
---

Releasing every claim on a host should bring back every engine those claims stopped, including an engine that occupies more than one of the claimed GPUs. Today such an engine can be left stopped.

## Discussion

Claim one of the engine's GPUs, and the claim stops it and records it to be restarted. Claim another of its GPUs, and that claim finds the engine already stopped, so it records nothing. Release the first claim, and the engine stays stopped because the second still holds one of its GPUs. Release the second, and it has nothing to restart. The engine then has to be started by hand, as [`harness.md`](../../current/harness.md#claims) says.

Every host in the local-inference example has a single GPU, so this waited.
