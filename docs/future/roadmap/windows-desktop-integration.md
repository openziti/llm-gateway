---
title: windows desktop integration
state: inbox
created: 2026-12-17
tags: [feature, spike]
source: local-inference client close-out
---

Run `dfw`'s tray trial on a real Windows desktop, then build Windows launcher installation and removal and opt-in start at login. Wire both switches in the client window to those Windows operations and verify them on that desktop.

## background

The tagless client cross-compiles for Windows. The tray and native window still need a live Windows check. Linux already has the launcher and login behavior to carry over. See the [desktop client guide](../../current/desktop-client.md#desktop-launcher-and-start-at-login).
