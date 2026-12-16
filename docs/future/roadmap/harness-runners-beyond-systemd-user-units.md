---
title: harness runners beyond systemd user units
state: inbox
created: 2026-12-16
tags: [feature]
source: local-inference harness close-out
---

Let a harness start and stop engines that are not systemd user units. Docker containers and similar come first, and are expected if the local-inference work merges. System units, launchd, and Windows services are further out.

## Discussion

The lab is systemd user units throughout, so that is the only runner built. It sits behind a seam in `harness/runner.go`, and the rule for any runner added there is the one the first follows: it starts and stops something the host already defines, and never assembles what to run from a request.

One question waits for the container runner. Access to the Docker daemon is ordinarily equivalent to root on the host, and the harness runs unprivileged today, as the account that owns the engines. That footing has to be reconsidered before a container runner is built.
