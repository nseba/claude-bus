---
name: continuity-resume
description: Resume a paused or interrupted claude-bus continuity and carry on working through its queue.
argument-hint: "[continuity id]"
disable-model-invocation: true
---

Resume the continuity: `$ARGUMENTS`

1. Without an id, run `claude-bus continuity list --all` and pick the paused
   or unfinished one; if there are several, ask which.
2. `claude-bus continuity show <id> --log 20` and read where it stands:
   interrupted items, their last progress, anything blocked or failed.
3. If it is paused or cancelled: `claude-bus continuity resume <id>`.
   Failed items the user wants tried again: `claude-bus continuity retry <id> <item>`.
4. Tell the user in two or three lines what is left, then work the loop from
   the `continuity` skill: `claude-bus continuity next <id> --wait 9m`. It
   hands back interrupted work first, with its history; continue from the
   checkpoint instead of starting the item over.
