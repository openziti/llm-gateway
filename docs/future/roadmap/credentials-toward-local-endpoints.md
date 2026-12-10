---
title: credentials toward local endpoints
state: inbox
created: 2026-12-10
tags: [feature]
source: local-inference hub close-out
---

Let a local endpoint carry a credential the gateway sends upstream, so it can reach a backend that requires a key: another gateway, or an engine started with its own API key.

## Discussion

The local provider sends no `Authorization` header upstream, so such a backend answers `401` to every probe and completion. The hub deferred this because nothing in the example needs it: the desktop client is not a gateway, and it passes the caller's own key through. It comes due once a gateway dials another gateway.
