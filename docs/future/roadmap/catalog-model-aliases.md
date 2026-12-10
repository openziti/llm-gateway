---
title: catalog model aliases
state: inbox
created: 2026-12-10
tags: [feature]
source: local-inference hub close-out
---

Let the operator name one model id for engines that report different ids for the same model, so they join one pool in the catalog. An alias is a new resolution step: it must resolve before the `allowed_models` check, so the model checked is the model that runs (`deny-not-reroute`).

## Discussion

The hub deferred this until a case needs it. The lab's 3090 and 5090 engines are believed to both report `qwen3.8-27b`, which is what lets them pool today; that was never checked against the engines (journal, 2026-11-24). A `models:` declaration on an endpoint already decides what it serves, so an alias is only needed when two engines must answer to one name and at least one of them can't be declared under it.
