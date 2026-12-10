# CLAUDE.md snippet

With the `session-bus` plugin installed, its skills already teach Claude these
conventions. The snippet is still useful as a short reminder in `CLAUDE.md`.
Paste the block below into your user-level `~/.claude/CLAUDE.md` or into a
project's `CLAUDE.md`. Edit the project name and the heavy commands to match
the project.

---

```markdown
## claude-bus (coordination with other Claude sessions)

Other Claude Code sessions on this machine, on the host and in devcontainers,
share a coordination bus. At session start a `claude-bus` digest shows your
session id, the live peers, unread messages, lease holders and owner notes.

- **Heavy commands go through the `heavy` lease.** Wrap full builds, test suites
  and docker image builds:
  `claude-bus run --lease heavy -- make test`.
  It waits for a free slot, renews the lease while the command runs and
  releases it on exit. If the bus is down the command runs anyway.
- **Check owners before large edits.** Run `claude-bus note list proj:<project>/owner/`
  or call `bus_note_list`. If someone else owns the area, coordinate on the
  project channel first.
- **Claim an area with a note that expires.** For example:
  `claude-bus note set --ttl 2h --if-version 0 proj:<project>/owner/<path> "<what you are doing>"`.
  Delete the note when you finish (`claude-bus note del <key>`).
- **Record decisions** that other sessions should respect under
  `proj:<project>/decision/<topic>`.
- **Announce significant work.** When you start or finish a significant task,
  post one line: `claude-bus post proj:<project> "starting: migrate auth to OIDC"`.
- **Address a session directly.** Mention its label as `@<label>`, or post with
  `--kind request` when you need someone to act.
- **Don't sleep or poll while blocked on another session.** Call `bus_wait`
  (MCP) or run `claude-bus wait --timeout 30m` (CLI) in the foreground. Both
  return as soon as a message arrives.
- **Don't start a background bus listener.** A claude-bus hook wakes the
  session when a request or a message addressed to it arrives, also while it
  is idle and after compaction. Its reminder starts with `claude-bus:`.
- **Large tasks run as a continuity.** When asked to use continuity or to run
  a large task autonomously, plan it as a work queue
  (`claude-bus continuity create --plan -`), then loop:
  `claude-bus continuity next <id> --wait 9m`, do the item, record progress
  with `claude-bus continuity progress <id> <item> "<checkpoint>"`, close it
  with `done`, `fail`, `block` or `release`. Add work you discover with
  `claude-bus continuity add`. On a pause, release your item with a checkpoint
  and stop.
- **MCP tools:** pass `session=<your id>`. The id is in the SessionStart context
  and in `$CLAUDE_CODE_SESSION_ID`.
```
