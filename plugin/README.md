# session-bus plugin

Claude Code plugin for [claude-bus](https://github.com/nseba/claude-bus), a
local coordination bus for parallel Claude Code sessions on the macOS host and
in devcontainers.

```
/plugin marketplace add nseba/claude-bus
/plugin install session-bus@session-bus
```

Skills Claude uses on its own: `bus-coordination`, `heavy-work`,
`claiming-work` and `continuity` (a shared, resumable work queue for long
autonomous runs). Slash commands: `status`, `post`, `ask`, `claim`, `release`,
`handoff`, `dashboard`, `setup`, and `continuity-start`, `continuity-join`,
`continuity-status`, `continuity-stop`, `continuity-resume`.

Requires the `claude-bus` binary and a running daemon. See the
[main README](../README.md#hook-up-claude-code) for what the plugin provides.
