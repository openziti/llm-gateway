---
title: desktop window server protection
state: inbox
created: 2026-12-17
tags: [enhancement]
source: local-inference client close-out
---

Protect the desktop client's window server from other programs and accounts on the same machine before releasing or publicizing the client. Shore up `dfw` so the window can present a credential the server checks, or port the client to `dfx2` and use its protection for the window's backend. Verify that the intended window can still use status and control while a separate local caller is refused.

## why

The loopback listener checks `Host` and `Origin` to keep foreign web pages out. Other accounts and programs on the machine can still reach it and act with the client's hub key, including controlling engines and GPUs when the key is `root`. The prototype accepts that gap. Closing it gates release. See the [desktop client guide](../../current/desktop-client.md#who-can-reach-it) and the [client close-out](../../journal/2026-12-17.md#local-inference-epic-client-close-out).
