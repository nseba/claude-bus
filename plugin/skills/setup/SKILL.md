---
name: setup
description: Install or repair claude-bus for this machine or devcontainer - binary, daemon, token, hooks and MCP - and diagnose problems.
disable-model-invocation: true
allowed-tools: Bash(claude-bus:*), Bash(command -v:*), Bash(uname:*), Bash(ls:*), Bash(launchctl print:*), Bash(curl -s*127.0.0.1:7777/v1/health*), Bash(curl -s*host.docker.internal:7777/v1/health*)
---

Get claude-bus working here. Never print the token or the contents of token files.

1. **Binary.** `command -v claude-bus || ls ~/.local/bin/claude-bus`. If
   missing:
   - macOS host: `go install github.com/nseba/claude-bus/cmd/claude-bus@latest`
     or download the release binary for `$(uname -sm)` from
     https://github.com/nseba/claude-bus/releases into `~/.local/bin`; from a
     clone, `make install-macos` installs the binary and the launchd daemon.
   - devcontainer: `bash /opt/claude-bus/install.sh` if the share is mounted,
     otherwise download the linux release binary.
2. **Daemon.** `claude-bus doctor`. On macOS, if the daemon is down:
   `launchctl print gui/$(id -u)/com.claude-bus` and the log under
   `~/Library/Logs/claude-bus/`. `make install-macos` (re)installs it.
3. **Token.** Doctor reports where it looks. On the host it is
   `<data dir>/token`; in a container `/opt/claude-bus/token` or
   `~/.local/share/claude-bus/token`, or `CLAUDE_BUS_TOKEN_FILE`.
4. **Duplicates.** This plugin provides hooks and MCP. If `claude-bus doctor`
   shows hooks installed in settings.json too, run
   `claude-bus install-plugin` (it removes the install-hooks entries) or
   `claude-bus install-hooks --uninstall`.
5. Re-run `claude-bus doctor` and report each line that is not ok, with the fix.
