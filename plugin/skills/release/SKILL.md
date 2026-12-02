---
name: release
description: Release claude-bus claims held by this session (all of them, or one path).
argument-hint: "[path]"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*)
---

Release claims: `$ARGUMENTS`

1. List claims: `claude-bus note list --json` and keep the `owner/` notes whose
   `updated_by` is this session (`$CLAUDE_CODE_SESSION_ID`). If a path was
   given, keep only that one.
2. Delete each: `claude-bus note del <key>`.
3. Post one line to the project channel saying what was released and whether
   the work is finished.
4. Also check `claude-bus lease status` for leases held by this session and
   release stray ones with `claude-bus lease release <id>`.
