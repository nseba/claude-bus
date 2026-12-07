---
name: continuity-join
description: Join a running claude-bus continuity as a worker and take items from its queue.
argument-hint: "[continuity id]"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*)
---

Join a continuity as a worker: `$ARGUMENTS`

1. Without an id, run `claude-bus continuity list` and pick the open one on
   this session's channels; if there are several, ask which.
2. `claude-bus continuity join <id>`, then read the queue it prints: the goal,
   who holds what, and which items are meant for this session or its project.
3. Work the loop from the `continuity` skill:
   `claude-bus continuity next <id> --wait 9m` (Bash timeout 600000), do the
   item, record progress, close it, repeat. Take only items that `next` hands
   out. Stay in this repository; items for other projects belong to their
   sessions.
