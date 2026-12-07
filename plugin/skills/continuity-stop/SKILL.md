---
name: continuity-stop
description: Pause a claude-bus continuity - every session checkpoints its item and stops; the queue keeps its state for a later resume.
argument-hint: "[continuity id] [reason]"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*), Bash(git status:*), Bash(git diff:*)
---

Pause the continuity: `$ARGUMENTS`

1. `claude-bus continuity pause <id> "<reason>"` (the id may be left out when
   this session is in exactly one). Other sessions are told to checkpoint and
   stop.
2. If this session holds an item, write its checkpoint from the conversation
   and `git status`: what is finished, what is half done and where (files,
   branch), the exact next step and how to verify. Then
   `claude-bus continuity release <id> <item> "<checkpoint>"`.
3. Show `claude-bus continuity show <id>` and tell the user how to continue
   later: `/session-bus:continuity-resume <id>`. Then stop; start no new item.

To stop only this session and let the others go on, use
`claude-bus continuity leave <id>` instead of pausing.
