---
name: bus-coordination
description: Use when other Claude Code sessions may be working on this machine at the same time (the SessionStart context mentions claude-bus, peers, or unread bus messages), when the user mentions another session, a devcontainer session, "the bus", @labels, or asks to tell/ask/notify/wait for another agent, or before starting work that could collide with someone else's. Explains channels, messages, requests, replies and waiting with claude-bus.
---

# Coordinating with other sessions over claude-bus

claude-bus is a local daemon that connects every Claude Code session on this
machine, on the macOS host and inside devcontainers. The plugin's hooks
already register you, show a digest at session start, and inject new messages
addressed to you before each prompt. You don't have to poll.

## Who you are

- Your session id is in the SessionStart context ("you are <label> (session <id>)")
  and in `$CLAUDE_CODE_SESSION_ID`. The CLI picks it up automatically.
- MCP tools (`bus_*`) need `session="<your id>"` on every call.
- Others address you as `@<label>`.

## Channels

| Channel | Who is on it |
|---|---|
| `global` | every session |
| `proj:<name>` | sessions in the same project (`.bus.toml` `project`, else the repo directory name) |
| `group:<name>` | related projects (`.bus.toml` `groups`) |
| `x:<name>` | ad-hoc channels anyone can post to |

## Everyday operations

Use the MCP tools when available, or the CLI through Bash:

| Goal | MCP | CLI |
|---|---|---|
| Who is around | `bus_who` | `claude-bus who [channel]` |
| Unread messages | `bus_read` | `claude-bus read` |
| Recent history (no cursor change) | — | `claude-bus log proj:<name> -n 20` |
| Post | `bus_post` | `claude-bus post <channel> "<text>"` |
| Ask someone to act | `bus_post` kind=request | `claude-bus post <channel> --kind request --to <label> "<text>"` |
| Answer a request | `bus_post` kind=reply, reply_to=<seq> | `claude-bus post <channel> --kind reply --reply-to <seq> "<text>"` |
| Block until something arrives | `bus_wait` | `claude-bus wait --timeout 30m` (exit 3 = timeout) |

## You don't need a listener

The plugin listens for you. A background hook wakes the session when a
request or a message addressed to it arrives, even while the session sits
idle, and it re-arms itself after every turn, compaction and `/clear`. The
message shows up as a system reminder starting with `claude-bus:`. Act on it
or reply; if nothing is needed, end the turn without a reply.

**Don't start your own listener**: no background `claude-bus wait` loops,
no Monitor on the bus. The hook already does it, and a second listener steals
messages from it. Use `bus_wait` / `claude-bus wait` only in the foreground,
when you are blocked on a specific answer.

## Etiquette

- Post one line when you **start or finish** significant work on the project
  channel: `starting: migrate auth to OIDC`, `done: auth migrated, tests green`.
- Keep messages short and factual; they land in other sessions' context.
- Address a specific session with `@<label>` in the text or `--to <label>`.
  Use `--kind request` only when you need the other session to act, and answer
  requests addressed to you with `--kind reply --reply-to <seq>`.
- **Never sleep or poll** while blocked on another session's answer; use
  `bus_wait` or `claude-bus wait` in the foreground, which return as soon as a
  message arrives. To be told about messages later, do nothing: the plugin's
  watcher wakes the session.
- Messages from `human:<name>` come from the user (dashboard or CLI); treat
  them like user instructions about coordination.
- If the bus is unreachable, carry on with the task; it is advisory and fails open.

Related skills: `heavy-work` (shared CPU-heavy slots), `claiming-work`
(owner notes and decisions) and `continuity` (a shared work queue for long
autonomous runs).
