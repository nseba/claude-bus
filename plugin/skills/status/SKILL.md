---
name: status
description: Show the claude-bus state - live sessions, lease holders and queues, owner claims and unread messages.
argument-hint: "[channel]"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*)
---

Show the current state of the coordination bus.

Run these (they are read-only except `read --peek`, which doesn't move cursors):

```sh
claude-bus who $ARGUMENTS
claude-bus lease status
claude-bus note list
claude-bus read --peek $ARGUMENTS
```

Then summarize in a few lines: who is live and where (host or devcontainer,
project, branch, status), which leases are held or queued, which areas are
claimed (`owner/` notes) and anything unread that needs action, especially
requests addressed to this session. If the bus is unreachable, say so and
suggest `/session-bus:setup`.
