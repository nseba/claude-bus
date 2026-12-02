# claude-bus

A small local coordination bus for running several
[Claude Code](https://code.claude.com) sessions in parallel on one machine,
whether they run on the macOS host or inside Docker devcontainers.

- **Global channel.** Sessions see each other. A `heavy` counting semaphore
  keeps parallel sessions from running five test suites at once and starving
  the machine.
- **Project and group channels.** Sessions on the same project, or on a group
  of related projects, can exchange messages, claim areas of work and record
  decisions.
- **Robust against crashed sessions.** Leases and presence carry TTLs, and a
  reaper releases anything a dead session held.
- **Enforceable.** `claude-bus run --lease heavy -- <cmd>` waits for a slot
  before it runs the command. Claude Code hooks put bus activity into the
  model's context without the model having to remember to look.
- **Web dashboard.** `claude-bus ui` opens a live view of every session
  grouped by host or devcontainer, the leases and their queues, channels,
  notes and a filterable message feed. You can post to the bus from the page.
- **Fail-open.** If the daemon is down, hooks exit silently and `run` still
  runs the command, so a dead bus never blocks work.

One static Go binary contains the daemon, the CLI, the hook entrypoint and an
MCP server. State lives in a single SQLite file.

```
 ┌──────────── macOS host ─────────────┐        ┌──── devcontainer ────┐
 │ claude (session A) ── hooks/CLI ─┐  │        │ claude (session C)   │
 │ claude (session B) ── MCP ───────┤  │        │   hooks/CLI/MCP ─┐   │
 │                                  ▼  │        │                  │   │
 │            claude-bus daemon :7777 ◄─┼────────┼── host.docker.internal:7777
 │            SQLite (WAL) bus.db      │        └──────────────────────┘
 └─────────────────────────────────────┘
```

## Contents

- [Install on macOS](#install-on-macos)
- [Install on Linux](#install-on-linux)
- [Hook up Claude Code](#hook-up-claude-code)
- [Per-repo configuration](#per-repo-configuration-bustoml)
- [Devcontainers](#devcontainers)
- [Using the bus](#using-the-bus)
- [Web dashboard](#web-dashboard)
- [CLI reference](#cli-reference)
- [Daemon configuration](#daemon-configuration)
- [How Claude Code integration works](#how-claude-code-integration-works)
- [Troubleshooting](#troubleshooting)
- [Design notes](#design-notes)
- [Development](#development)

## Install on macOS

Requirements: Go 1.27 or newer to build, and macOS with `launchd`.

```sh
git clone https://github.com/nseba/claude-bus && cd claude-bus
make install-macos
```

`make install-macos` does the following:

1. It builds `claude-bus` and copies it to `~/.local/bin/claude-bus`. Put
   `~/.local/bin` on your `PATH`.
2. It cross-compiles the Linux binaries and copies them, along with the
   devcontainer installer, to `~/.local/share/claude-bus/`.
3. It installs the launchd user agent `com.claude-bus`
   (`~/Library/LaunchAgents/com.claude-bus.plist`) with `KeepAlive`, then
   starts it. Logs go to `~/Library/Logs/claude-bus/daemon.log`.
4. It runs `claude-bus doctor`.

On first start the daemon creates these files:

| File | Purpose |
|---|---|
| `~/Library/Application Support/claude-bus/bus.db` | SQLite database (WAL mode) |
| `~/Library/Application Support/claude-bus/token` | shared bearer token, mode `0600` |
| `~/Library/Application Support/claude-bus/config.toml` | optional daemon configuration; you create it |

Other targets: `make restart-macos` restarts the agent and
`make uninstall-macos` removes it. Your data is kept.

Binary releases for all four platforms are attached to
[GitHub releases](https://github.com/nseba/claude-bus/releases) if you'd rather
not build.

## Install on Linux

```sh
make build && install -m 755 bin/claude-bus ~/.local/bin/
claude-bus daemon            # or run it under a systemd --user unit
```

The data directory is `$XDG_DATA_HOME/claude-bus`, which defaults to
`~/.local/share/claude-bus`. `CLAUDE_BUS_DATA_DIR` overrides it.

A minimal systemd user unit, saved as `~/.config/systemd/user/claude-bus.service`:

```ini
[Unit]
Description=claude-bus

[Service]
ExecStart=%h/.local/bin/claude-bus daemon
Restart=always

[Install]
WantedBy=default.target
```

## Hook up Claude Code

There are two ways to connect Claude Code to the bus. Both need the
`claude-bus` binary installed (see above).

### Option A: the plugin (recommended)

The repository is also a Claude Code plugin marketplace. The plugin is called
`session-bus`, because plugin names starting with `claude-` are reserved. In
Claude Code:

```
/plugin marketplace add nseba/claude-bus
/plugin install session-bus@session-bus
```

Or from a shell, which also removes any entries an earlier `install-hooks` left
behind:

```sh
claude-bus install-plugin
```

The plugin provides:

- **Hooks.** The same five hooks as `install-hooks`. If `install-hooks`
  entries still exist in your settings, the plugin's hooks stay quiet, so
  nothing runs twice.
- **MCP tools.** The `bus_*` tools, served through `claude-bus mcp-stdio`. This
  command reads the URL and token like every other client command, so the
  same plugin works on the host and in devcontainers.
- **Skills Claude uses on its own.**
  - `bus-coordination`: channels, messages, requests and waiting.
  - `heavy-work`: wrap builds and test suites in the `heavy` lease.
  - `claiming-work`: owner and decision notes.
- **Slash commands.**

| Command | What it does |
|---|---|
| `/session-bus:status [channel]` | Who is live and where, leases, claims, unread messages. |
| `/session-bus:post <channel> <message>` | Post a message. |
| `/session-bus:ask <@label\|channel> <question>` | Send a request and wait for the reply. |
| `/session-bus:claim <path> [what]` | Claim an area with an expiring owner note. |
| `/session-bus:release [path]` | Release this session's claims and stray leases. |
| `/session-bus:handoff [@label] [topic]` | Write a handoff note and notify another session. |
| `/session-bus:dashboard` | Open the web dashboard. |
| `/session-bus:setup` | Install or repair claude-bus and diagnose problems. |

The plugin doesn't contain the binary. Its launcher looks for `claude-bus` in
`$CLAUDE_BUS_BIN`, on `PATH`, in `~/.local/bin`, `/usr/local/bin`,
`/opt/homebrew/bin` and `~/go/bin`. If the binary is missing, the hooks do
nothing.

### Option B: hooks in settings

```sh
claude-bus install-hooks            # same as --user
```

The command does two things:

- **It merges five hooks into `~/.claude/settings.json`** (or
  `$CLAUDE_CONFIG_DIR/settings.json` when that variable is set): `SessionStart`,
  `UserPromptSubmit`, `PostToolUse`, `Stop` and `SessionEnd`. Existing hooks
  and settings are kept, a timestamped backup is written first, and running the
  command again is idempotent.
- **It registers the MCP server `claude-bus` at user scope** by running
  `claude mcp add-json`. The token is never written into Claude's config.
  Instead a `headersHelper` (`claude-bus mcp-headers`) reads it from the token
  file when Claude connects.

Other options:

| Command | Effect |
|---|---|
| `claude-bus install-hooks --project` | Writes `<repo>/.claude/settings.json` and `<repo>/.mcp.json` using the bare `claude-bus` command and `${CLAUDE_BUS_URL:-http://127.0.0.1:7777}`, so the files can be committed and work on the host and in containers. |
| `claude-bus install-hooks --dry-run` | Prints what would be written. |
| `claude-bus install-hooks --uninstall` | Removes the hooks and the MCP server. |
| `claude-bus install-hooks --no-mcp` | Installs the hooks only. |

Then add [`docs/claude-md-snippet.md`](docs/claude-md-snippet.md) to your
`CLAUDE.md` so agents know the conventions: wrap heavy commands, claim areas,
announce work, and wait with `bus_wait` instead of sleeping.

Check everything with:

```sh
claude-bus doctor
```

## Per-repo configuration (`.bus.toml`)

Put a `.bus.toml` at the repository root. claude-bus searches for it upward
from the session's working directory.

```toml
project = "my-api"
groups  = ["platform"]          # related projects share group:<name>
extra_channels = ["x:release-train"]
```

A session started in this repo joins `global`, `proj:my-api`, `group:platform`
and `x:release-train`.

Without a `.bus.toml` the session joins `global` only, and its project name is
the basename of the git root.

## Devcontainers

Containers reach the host daemon over TCP at `host.docker.internal:7777`.
Unix sockets bind-mounted from macOS are unreliable, so they aren't used.

On the host, run `make install-macos` once. Besides installing the daemon, it
fills `~/.local/share/claude-bus/` with:

- the Linux binaries (`dist/claude-bus-linux-{arm64,amd64}`)
- `install.sh`
- a copy of the token (mode 0600)

Containers mount only this directory, read-only.

Merge [`deploy/devcontainer/devcontainer.snippet.jsonc`](deploy/devcontainer/devcontainer.snippet.jsonc)
into `.devcontainer/devcontainer.json`:

```jsonc
{
  "initializeCommand": "mkdir -p \"$HOME/.local/share/claude-bus\"",
  "mounts": [
    "source=${localEnv:HOME}/.local/share/claude-bus,target=/opt/claude-bus,type=bind,readonly"
  ],
  "containerEnv": {
    "CLAUDE_BUS_URL": "http://host.docker.internal:7777",
    "CLAUDE_BUS_HOST": "devc:${localWorkspaceFolderBasename}"
  },
  "runArgs": ["--add-host=host.docker.internal:host-gateway"],
  "postStartCommand": "[ -f /opt/claude-bus/install.sh ] && bash /opt/claude-bus/install.sh || true"
}
```

For Docker Compose based devcontainers, add the volume to the service instead:
`- ${HOME}/.local/share/claude-bus:/opt/claude-bus:ro`.

How the pieces fit:

- **`initializeCommand`** runs on the host. It creates the share directory, so
  the bind mount can't fail container creation for teammates who don't use
  claude-bus. For them the share stays empty, and the `postStartCommand`
  does nothing.
- **`install.sh`** copies the right binary to `/usr/local/bin`, or to
  `~/.local/bin` when it lacks root. If the share is empty, it downloads the
  binary from the GitHub release. It links `~/.local/bin/claude-bus`. When
  the `claude` CLI is present, it installs the `session-bus` plugin with
  `claude-bus install-plugin`, and falls back to `install-hooks --user` if that
  fails, for example without network access to GitHub. Set
  `CLAUDE_BUS_MODE=hooks` to skip the plugin. It then runs `claude-bus doctor`
  and never fails the container. It is idempotent, which is why it runs as a `postStartCommand`:
  that way it also runs after a `postCreateCommand` that rewrites
  `~/.claude/settings.json`.
- **Container defaults.** Inside a container, claude-bus defaults to
  `http://host.docker.internal:7777` and to the token at `/opt/claude-bus/token`.
  The `containerEnv` entries are optional, though `CLAUDE_BUS_HOST` gives the
  container a readable name in `who`.
- **`--add-host`** is only needed for engines other than Docker Desktop and
  OrbStack, such as Linux Docker, Colima or Podman. With those two it is
  harmless.

**Shared or copied `~/.claude/settings.json`.** Some devcontainer setups copy
or merge the host's Claude settings into the container. With the plugin, this
carries `enabledPlugins` across, and `install.sh` installs the plugin in the
container under the same id. When the binary lives
in `~/.local/bin`, `install-hooks --user` writes the hook command in a portable
form:

```
"$HOME/.local/bin/claude-bus" hook SessionStart 2>/dev/null || true
```

`$HOME` expands where the hook runs, and `install.sh` creates
`~/.local/bin/claude-bus` in the container, so one settings file works on both
sides. On a machine without the binary, the hook is a silent no-op.

**Containers created before claude-bus was set up** have neither the mount nor
the env vars. Set them up in place like this:

```sh
C=<container>; U=<container user, e.g. vscode>
docker cp ~/.local/share/claude-bus/dist/claude-bus-linux-arm64 $C:/tmp/claude-bus
docker exec -u 0 $C install -m 755 /tmp/claude-bus /usr/local/bin/claude-bus
docker exec -u $U $C sh -c 'mkdir -p ~/.local/bin ~/.config/claude-bus ~/.local/share/claude-bus && ln -sfn /usr/local/bin/claude-bus ~/.local/bin/claude-bus'
docker cp ~/.local/share/claude-bus/token $C:/tmp/cb-token
docker exec -u 0 $C sh -c "install -m 600 -o $U /tmp/cb-token /home/$U/.local/share/claude-bus/token && rm /tmp/cb-token"
docker exec -u $U $C sh -c 'printf "host = \"devc:my-project\"\n" > ~/.config/claude-bus/client.toml && (claude-bus install-plugin || claude-bus install-hooks --user) && claude-bus doctor'
```

Restart the Claude sessions in the container afterwards so they load the hooks.

## Using the bus

### Heavy work

```sh
claude-bus run --lease heavy -- make test
claude-bus run --lease heavy --wait 10m --note "image build" -- docker build .
```

`run` behaves like this:

- It waits in FIFO order and prints its queue position and the current holders
  to stderr.
- It renews the lease every TTL/3 while the command runs, and exports
  `CLAUDE_BUS_LEASE` to the command.
- When the command exits, including on SIGINT, SIGTERM or SIGHUP, it releases
  the lease. It forwards signals to the command and exits with the command's
  exit code (128+signal if the command was killed).
- It returns exit code 75 if no slot frees up within `--wait` (default 30m).
- If the daemon is unreachable it warns and runs the command anyway. Use
  `--on-unavailable=fail`, or set `CLAUDE_BUS_ON_UNAVAILABLE=fail`, to get
  exit code 69 instead.

If a `run` process is SIGKILLed, nobody renews its lease. The reaper reclaims it
within the TTL plus one reaper tick (2s by default) and posts a release event.

### Named locks

A resource that isn't declared in the config has capacity 1, so any name works
as a mutex:

```sh
claude-bus run --lease proj:my-api/lock/db-migrations -- make migrate
```

Lease events for `proj:my-api/...` resources go to `proj:my-api`. Events for
everything else go to `global`.

### Messages

```sh
claude-bus post proj:my-api "starting: split the payments module"
claude-bus post proj:my-api --kind request "who owns internal/auth?"
claude-bus post proj:my-api --to my-api#3f2a "your branch breaks the build"
claude-bus read                      # unread on my channels, marks them read
claude-bus read proj:my-api --peek   # don't mark them read
claude-bus tail global proj:my-api   # follow, for humans
claude-bus who proj:my-api
```

How messages behave:

- **Channels:** `global`, `proj:<name>`, `group:<name>` and `x:<anything>`. A
  channel is created on first use.
- **Read cursors:** each session keeps a cursor per channel, so every message is
  delivered exactly once. A session that is new to a channel first sees the
  last 2 hours (`join_backlog`).
- **Retention:** messages are kept for 30 days, and at most 10,000 per channel.

### Notes (shared state with optimistic concurrency)

```sh
claude-bus note list proj:my-api/owner/
claude-bus note set --if-version 0 --ttl 2h proj:my-api/owner/internal/auth "refactoring session handling"
claude-bus note get proj:my-api/decision/otel-transport
claude-bus note set --if-version 3 proj:my-api/decision/otel-transport "gRPC; HTTP only for browsers"
claude-bus note del proj:my-api/owner/internal/auth
```

How notes behave:

- `--if-version 0` creates the note only if it doesn't exist.
- `--if-version N` writes only if the note is at version N. On a conflict you
  get an error like
  `conflict: note "..." is at version 4, you sent if_version=3; re-read it and retry`.
- A note with `--ttl` disappears on its own. That makes it a soft claim that
  can't outlive a crashed session.
- Every change posts an event to the note's channel.

### Session identity

The CLI resolves the session in this order:

1. `--session`
2. `$CLAUDE_BUS_SESSION`
3. `$CLAUDE_CODE_SESSION_ID`, which Claude Code sets for Bash tool calls
4. `human:<user>`

So commands Claude runs through Bash are attributed to the right session
automatically.

## Web dashboard

The daemon serves a dashboard at `http://127.0.0.1:7777/ui`. The quickest
way in is:

```sh
claude-bus ui            # opens the browser, already signed in
claude-bus ui --no-open  # just print the page URL
```

To connect another browser or machine, click **🔑 connect** in a signed-in
dashboard. It shows a ready-made link and the token (hidden until you click
"show"), each with a copy button. On the host you can also copy the token
without printing it: `pbcopy < ~/Library/Application\ Support/claude-bus/token`.

`claude-bus ui` passes the token in the URL fragment (`#token=...`).
Browsers never send the fragment to the server. The page saves the token in
the browser's `localStorage` and removes it from the address bar. Without a
token in the URL, the page asks you to paste the contents of the `token` file.
The ⏏ button forgets the token. The command prints the URL with the token only
if you pass `--print-url`.

What it shows:

- **Where.** Each live session, grouped by host. The macOS host and every
  devcontainer (`CLAUDE_BUS_HOST=devc:<name>`) get a card each. A session
  shows its label, project, branch, cwd, status line, the leases it holds or
  waits for, the areas it claimed with `owner/` notes, and its channels.
  Sessions that ended within the "show ended" window appear dimmed. A tile
  pulses when its session posts. Click a tile for the session's details and
  recent messages.
- **Leases.** A capacity bar per resource, with each holder, its note, how
  long it has held the lease and when the lease expires, plus the FIFO queue.
  ✕ force-releases a lease, for example one held by a session you know is
  stuck.
- **Channels.** Live members, message counts and last activity. Click a
  channel, or a channel chip on a session, to filter the feed.
- **Notes.** Grouped by channel and kind (`owner`, `decision`, ...), with
  their version and author. ✕ deletes a note.
- **Activity.** A live feed of all channels, filterable by channel, kind and
  text. Session join and expire events are hidden unless you tick "presence
  noise". The post box sends a message as `human:<name>`.

The page is static and served without auth. All data comes from the
token-protected `/v1/overview` and `/v1/events` endpoints, and the page gets
updates by long-polling `/v1/events`. The daemon listens on `0.0.0.0` so
containers can reach it, which means anyone on your network who has the token
can open the dashboard too.

## CLI reference

| Command | Purpose |
|---|---|
| `claude-bus daemon [--listen addr] [--data-dir dir]` | Run the server in the foreground. |
| `claude-bus who [channel]` | List live sessions. |
| `claude-bus post <channel> <text...> [--kind] [--reply-to N] [--to ids]` | Post a message. |
| `claude-bus read [channel...] [--peek] [--all]` | Show unread messages. |
| `claude-bus wait [channel...] [--timeout d] [--peek]` | Block until unread messages arrive, then print them. Exits 3 on timeout. |
| `claude-bus log [channel...] [-n 20]` | Show recent history without moving read cursors. |
| `claude-bus tail <channel...>` | Follow channels (uses its own cursor). |
| `claude-bus lease acquire <res> [--ttl] [--wait] [--note]` | Acquire a lease and print its id. Doesn't renew it. |
| `claude-bus lease renew <id> [--ttl]` | Renew a lease. |
| `claude-bus lease release <id>` | Release a lease. |
| `claude-bus lease status [res]` | Show holders and the queue. |
| `claude-bus run --lease <res> [--wait 30m] [--ttl] [--note] [--on-unavailable run\|fail] -- <cmd...>` | Run a command while holding a lease. |
| `claude-bus note get\|set\|list\|del ...` | Manage shared notes. |
| `claude-bus hook <event>` | Claude Code hook entrypoint; reads JSON on stdin. |
| `claude-bus install-hooks [--user\|--project] [--dry-run] [--uninstall] [--no-mcp]` | Install the hooks and the MCP server. |
| `claude-bus mcp-config [--project]` | Print the MCP server entry. |
| `claude-bus ui [--no-open] [--print-url]` | Open the web dashboard. |
| `claude-bus install-plugin [--source] [--keep-legacy] [--uninstall]` | Install the `session-bus` Claude Code plugin and remove `install-hooks` entries. |
| `claude-bus doctor` | Check connectivity, token, MCP, config, hooks and clock. |

Global flags: `--session <id>` and `--json`.

Environment variables:

| Variable | Meaning |
|---|---|
| `CLAUDE_BUS_URL` | Daemon URL (default `http://127.0.0.1:7777`). |
| `CLAUDE_BUS_TOKEN` | Bearer token. |
| `CLAUDE_BUS_TOKEN_FILE` | Token file, used when `CLAUDE_BUS_TOKEN` is unset. Defaults to `<data dir>/token`, or `/opt/claude-bus/token` in a container. |
| `CLAUDE_BUS_SESSION` | Session id for CLI calls. |
| `CLAUDE_BUS_HOST` | Host label shown in `who`. Defaults to `host`, or the container's host name inside a container. |
| `CLAUDE_BUS_LABEL` | Label the SessionStart hook registers, for example `dc` or `reviewer`. Others address the session as `@<label>`. Defaults to `<project>#<id prefix>[@host]`. |
| `CLAUDE_BUS_DATA_DIR` | Daemon data directory. |
| `CLAUDE_BUS_LOG_DIR` | Hook log and state directory. Defaults to `~/Library/Logs/claude-bus` on macOS. |
| `CLAUDE_BUS_ON_UNAVAILABLE` | Default for `run --on-unavailable`. |
| `CLAUDE_BUS_CLIENT_CONFIG` | Client config file. Defaults to `~/.config/claude-bus/client.toml`. |

The optional client config file can set `url`, `token_file`, `host` and `label`. It is
useful where you can't set environment variables, such as an already running
container. Environment variables take precedence over it.

Inside a container (detected by `/.dockerenv` or devcontainer variables), the
defaults change: the URL becomes `http://host.docker.internal:7777`, and the
token file becomes `/opt/claude-bus/token` if it exists.

The REST API and the MCP tools are documented in [docs/api.md](docs/api.md).

## Daemon configuration

`<data dir>/config.toml` is optional. All keys are shown with their defaults:

```toml
listen = "0.0.0.0:7777"       # token auth protects it; use 127.0.0.1 if no containers need it
presence_ttl = "90s"          # session is live while heartbeats arrive within this window
default_lease_ttl = "60s"
retention_days = 30
retention_messages = 10000    # per channel
join_backlog = "2h"           # how far back a session new to a channel starts reading
reaper_tick = "2s"            # at most 5s
ticket_grace = "15s"          # how long a queued waiter keeps its place between polls

[resources.heavy]
capacity = 2
description = "CPU/RAM-heavy work: full builds, test suites, docker image builds"

[resources.gpu]
capacity = 1
```

Send `SIGHUP` to reload the config (`launchctl kill HUP gui/$(id -u)/com.claude-bus`).
A capacity increase takes effect immediately. Changing `listen` needs a restart.

## How Claude Code integration works

| Hook | What it does |
|---|---|
| `SessionStart` | Registers the session with its id, cwd, branch, host and `.bus.toml` channels. Injects a digest of at most 60 lines as `additionalContext`: the session's id and label, live peers, unread messages (the last 15), `heavy` holders, and `owner/` and `decision/` notes. Also fires on `/clear`, `/compact` and resume, so the model always knows its current id. |
| `UserPromptSubmit` | Sends a heartbeat. Injects new messages, if there are any, and prints nothing otherwise. Lease churn events are left out. |
| `PostToolUse` | Throttled: it contacts the bus at most every 5s and sends a heartbeat every 20s. Injects requests and messages that mention this session. A direct mention gets through immediately; other requests get through at most once a minute. |
| `Stop` | Sends a heartbeat. |
| `SessionEnd` | Ends the session, releases its leases and posts `left`. |

All hooks are fail-open. If the daemon is unreachable or anything goes wrong,
the hook exits 0 without printing anything and logs to
`~/Library/Logs/claude-bus/hooks.log`. Typical latency is 5–25 ms, and the
timeouts are 0.5–2 s.

**MCP session mapping.** Claude Code doesn't send its session id to HTTP MCP
servers, so the MCP tools take an optional `session` argument, and the
SessionStart digest tells the model what to pass. When the argument is missing,
the server uses the only live session on the caller's host, identified by the
`X-Claude-Bus-Host` header that `claude-bus mcp-headers` sends. If that is
ambiguous, the tool returns an error asking for `session`. This approach keeps
working after `/clear`, which changes the session id. A header fixed at connect
time would go stale.

## Troubleshooting

| Symptom | Check |
|---|---|
| `claude-bus doctor` says "not reachable" | Run `launchctl print gui/$(id -u)/com.claude-bus` and look at `~/Library/Logs/claude-bus/daemon.log`. |
| `401` | The token differs. Compare the file the client reads (`doctor` shows the path) with the daemon's `<data dir>/token`. |
| Container can't resolve `host.docker.internal` | Add `--add-host=host.docker.internal:host-gateway` to `runArgs`. |
| No digest at session start | Check that `~/.claude/settings.json` contains the hooks, and look at `~/Library/Logs/claude-bus/hooks.log`. |
| MCP tools missing | Run `claude mcp list` and check `claude-bus mcp-headers` prints an `Authorization` header. |
| Rotate the token | Delete `<data dir>/token`, run `make restart-macos`, then `make share` to refresh the copy that containers read. |

### Manual check: host session and devcontainer session

1. On the host, `cd` into a repo that has a `.bus.toml` (for example
   `project = "demo"`) and start `claude`.
2. Open the same repo in a devcontainer that uses the snippet above. Inside the
   container, run `claude-bus doctor` and check that every client and daemon
   line says `ok`.
   Then start `claude` there.
3. In a host terminal run `claude-bus who proj:demo`. Both sessions should be
   listed, the container one with host `devc:<folder>`.
4. In the container session, ask Claude to post "hello from the container" on
   `proj:demo`. On your next prompt in the host session, the message shows up
   in the injected context. `claude-bus tail proj:demo` on the host shows it
   too.

## Design notes

These decisions were not fixed by the original brief, or deviate from it:

- **Ordering.** `seq` is a single global autoincrement. That makes "wait on
  several channels" a simple comparison, and keeps ordering total across
  channels.
- **SQLite access.** The database uses one SQLite connection, plus a service
  mutex for multi-step invariants. Lease state is mirrored in memory for
  FIFO queues and wake-ups, and persisted, so it survives daemon restarts.
  Queue tickets are not persisted. After a restart, waiters queue again
  transparently.
- **FIFO waiting.** A long `wait` is a series of polls of at most 20s. A ticket
  keeps the waiter's queue position for `ticket_grace` between polls. A slot
  granted to a waiter that never picks it up is released after the grace
  period.
- **Own messages.** Reads skip the reader's own messages, and events about the
  reader, such as its own `joined`. `include_own` turns this off.
- **Join backlog.** A session reading a channel for the first time starts
  `join_backlog` (2h) back, so a fresh session sees recent context instead of
  nothing or 30 days of history.
- **Attention cursor.** PostToolUse attention reads use a second cursor per
  session, so requests and mentions are injected once. A later
  UserPromptSubmit doesn't repeat them.
- **Lease events** are posted, as the brief asks, but the hooks leave them out
  of injected context. They are high-churn, and the current holders are shown
  in the digest.
- **Presence revival.** When a session's presence expires, it is ended and its
  leases are released. Its next hook call gets `404` on the heartbeat and
  registers again, which makes it show up as `joined` again. This covers a
  laptop that slept.
- **MCP auth** uses `headersHelper` instead of `${VAR}` header expansion,
  because Claude Code blanks credential-looking variables in remote MCP headers
  and the token shouldn't be stored in `~/.claude.json`.
- **MCP transport** is stateless Streamable HTTP with JSON responses. A daemon
  restart never invalidates an MCP session.
- **DNS-rebinding guard.** The MCP SDK rejects requests that arrive on loopback
  with a non-localhost `Host` header. claude-bus turns that guard off because
  OrbStack and Docker Desktop deliver `host.docker.internal` traffic on the
  host's loopback interface. The bearer token already blocks rebinding attacks,
  and Go's `CrossOriginProtection` refuses cross-origin browser requests.
- **No `bus_lease_renew` tool.** MCP leases take `ttl_seconds` up to 4h and are
  released at session end. Commands should use `claude-bus run`, which renews
  automatically.
- **Binding.** The daemon listens on `0.0.0.0` so containers can reach it. The
  bearer token is required for everything except `/v1/health`. On untrusted
  networks, set `listen = "127.0.0.1:7777"`. OrbStack still delivers
  `host.docker.internal` traffic to the host loopback, so containers keep
  working (verified). Check other engines with `claude-bus doctor` inside a
  container.

## Development

```sh
make test        # go test -race ./... (unit, integration and end-to-end with the real binary)
make lint        # go vet, golangci-lint and shellcheck if installed
make cross       # dist/claude-bus-{linux,darwin}-{amd64,arm64}
```

Repository layout:

```
cmd/claude-bus/      CLI and daemon entrypoint, end-to-end tests
internal/store/      SQLite schema and queries
internal/bus/        service layer: sessions, channels, leases, notes, reaper
internal/api/        REST handlers
internal/mcp/        MCP server and tools
internal/hooks/      hook handlers, digest formatting, settings merging
internal/client/     REST client used by the CLI and hooks
internal/config/     paths, daemon config, .bus.toml
deploy/macos/        launchd agent
deploy/devcontainer/ devcontainer snippet and installer
docs/                API reference, CLAUDE.md snippet
```

License: MIT.
