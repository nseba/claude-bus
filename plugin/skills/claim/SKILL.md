---
name: claim
description: Claim an area of the code on claude-bus so other sessions know you are changing it.
argument-hint: "<path> [what you are doing] [--ttl 2h]"
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*)
---

Claim an area: `$ARGUMENTS`

1. Work out the project channel `proj:<name>` (`.bus.toml` or the repo
   directory name; `claude-bus doctor` shows it). The key is
   `proj:<name>/owner/<path>`, with `<path>` relative to the repo root.
2. Check overlapping claims: `claude-bus note list proj:<name>/owner/`.
   If another session owns the path or a parent/child of it, stop and report
   who holds it and since when; suggest `/session-bus:ask @<label> ...`.
3. Otherwise claim it, create-only, expiring by default after 2h:
   `claude-bus note set --ttl 2h --if-version 0 <key> "<what you are doing>"`.
   On a version conflict someone claimed it a moment ago: report that.
4. Announce it briefly: `claude-bus post proj:<name> "claimed <path>: <what>"`.
