---
title: gpu claims that expire or are scheduled
state: inbox
created: 2026-12-16
tags: [feature]
source: local-inference harness close-out
---

Let a GPU claim end by itself at a given time, or begin at one, so that a claim nobody remembers does not keep inference off a GPU indefinitely.

## Discussion

A forgotten claim is a real hazard: its engines stay stopped until someone releases it. For now the claim's age is shown plainly, and nothing acts on it.

The harness owns claims and keeps them in its state file, so an expiry would belong there, where it holds with no hub involved. The risk runs the other way too. Release starts the engines again, and an expiry that comes while the GPU is still in use would put them back on it.
