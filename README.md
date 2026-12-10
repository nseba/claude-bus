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
- **Continuity.** A persistent work queue for long autonomous runs. Claude
  plans a large task as items with dependencies, then works through them,
  alone or together with other sessions. Progress is recorded on every item,
  the plan can grow along the way, and the run can be paused and resumed at
  any point, by the same sessions or by new ones.
- **Robust against crashed sessions.** Leases and presence carry TTLs, and a
  reaper releases anything a dead session held.
- **Enforceable.** `claude-bus run --lease heavy -- <cmd>` waits for a slot
  before it runs the command. Claude Code hooks put bus activity into the
  model's context without the model having to remember to look.
- **Web dashboard.** `claude-bus ui` opens a live view of every session
  grouped by host or devcontainer, each continuity as a graph (order,
  parallel waves, which session does what), the leases and their queues,
  channels, notes and a filterable message feed. You can post to the bus from the page.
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
- [Continuity: autonomous runs over a shared work queue](#continuity-autonomous-runs-over-a-shared-work-queue)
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

- **Hooks.** The same hooks as `install-hooks`, including the `Watch` bus
  listener. Where an `install-hooks` entry in your settings runs the same
  hook, the plugin's copy stays quiet, so nothing runs twice.
- **MCP tools.** The `bus_*` tools, served through `claude-bus mcp-stdio`. This
  command reads the URL and token like every other client command, so the
  same plugin works on the host and in devcontainers.
- **Skills Claude uses on its own.**
  - `bus-coordination`: channels, messages, requests and waiting.
  - `heavy-work`: wrap builds and test suites in the `heavy` lease.
  - `claiming-work`: owner and decision notes.
  - `continuity`: plan a large task as a shared work queue and work through
    it autonomously; stop and resume at any point.
- **Slash commands.**

| Command | What it does |
|---|---|
| `/session-bus:status [channel]` | Who is live and where, leases, claims, unread messages. |
| `/session-bus:post <channel> <message>` | Post a message. |
| `/session-bus:ask <@label\|channel> <question>` | Send a request and wait for the reply. |
| `/session-bus:claim <path> [what]` | Claim an area with an expiring owner note. |
| `/session-bus:release [path]` | Release this session's claims and stray leases. |
| `/session-bus:handoff [@label] [topic]` | Write a handoff note and notify another session. |
| `/session-bus:continuity-start <task>` | Plan a large task as a work queue and run it to the end. |
| `/session-bus:continuity-join [id]` | Join a running continuity as a worker. |
| `/session-bus:continuity-status [id]` | Where a continuity stands: progress, holders, blockers. |
| `/session-bus:continuity-stop [id]` | Pause it: every session checkpoints and stops. |
| `/session-bus:continuity-resume [id]` | Resume a paused or interrupted continuity. |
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
| `claude-bus install-hooks --only Watch` | Installs just the named hooks. Claude Code applies settings changes to running sessions, but plugin changes only after `/reload-plugins` or a restart, so this gives already running sessions a new hook at once. |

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

## Continuity: autonomous runs over a shared work queue

A continuity is a work queue kept by the daemon. Give Claude a large task and
tell it to use continuity:

> Migrate authentication to OIDC across the API and the web app. Use
> continuity, and split the work with the session in the web repo.

or run `/session-bus:continuity-start <task>`. Claude then:

1. **Plans** the task as items, each with a title, a self-contained detail,
   the items it depends on and, optionally, who should do it.
2. **Creates** the continuity on the project channel (or a `group:` channel
   when several repositories take part) and joins it.
3. **Works the loop**: claim the next ready item, do it, record progress,
   close it, claim the next one, until the queue is empty.

In another session, `/session-bus:continuity-join` (or "join the continuity
and help") makes that session a second worker on the same queue.

### The queue

- An item is `pending`, `in_progress`, `done`, `failed`, `blocked` (needs
  you) or `skipped`. It is *ready* when it is pending and everything it
  depends on is done or skipped.
- Items without a dependency between them form a *wave* and run in parallel
  when more than one session takes part.
- `assignee` places work: a session label or id, or `proj:<name>` for whichever
  session works in that repository. Unassigned items go to whoever asks first.
  The assignee is told the moment its item becomes ready.
- The result a session writes when it finishes an item is handed to the
  sessions that claim the items depending on it.
- The plan is not fixed. Any member, and you from the dashboard or the CLI,
  can add items, change dependencies, reassign, skip or retry. Adding to a
  finished continuity reopens it.

```sh
claude-bus continuity create --title "Migrate auth to OIDC" --plan plan.json
claude-bus continuity show oidc-migration        # the queue, by wave
claude-bus continuity add oidc-migration --after api "Fix the flaky login test"
claude-bus continuity edit oidc-migration web --assign proj:web
claude-bus continuity log oidc-migration web     # an item's history
```

`plan.json`:

```json
{"id": "oidc-migration", "title": "Migrate auth to OIDC",
 "goal": "All services log in through OIDC; legacy cookies removed; e2e green.",
 "items": [
   {"id": "design", "title": "Decide token and session model", "detail": "…"},
   {"id": "api", "title": "API accepts OIDC tokens", "deps": ["design"], "assignee": "proj:api"},
   {"id": "web", "title": "Web login uses OIDC", "deps": ["design"], "assignee": "proj:web"},
   {"id": "e2e", "title": "Login e2e suite passes", "deps": ["api", "web"]}
 ]}
```

### Progress

Sessions record progress on the item they hold after each meaningful step,
and close every item with a result. Each record is kept in the continuity's
log, shown on the item in the dashboard and posted to the channel. If a
session holds an item for 10 minutes without recording anything, its next
tool call brings a reminder. The session also reports to you in its own
transcript: a line per finished item and a summary at the end.

### Stopping and resuming

| You want to | Do |
|---|---|
| Pause the whole run | `/session-bus:continuity-stop`, the ⏸ button in the dashboard, or `claude-bus continuity pause <id>` |
| Stop one session, let the others go on | tell it to leave, or `claude-bus continuity leave <id>` in it |
| Continue later | `/session-bus:continuity-resume <id>`, in the same session or a new one |
| Give up on it | `claude-bus continuity cancel <id>` (the history is kept; `delete` removes it) |

On a pause nothing new is handed out. Working sessions are told on their
next tool call, write a checkpoint on their item (what is done, what is next)
and stop. On resume, each session gets back the item it was working on, with
its history, and continues from the checkpoint.

The state lives in the daemon's database, not in a context window, so a run
also survives things nobody planned:

- **Compaction, `/clear`, a restarted session.** The SessionStart digest names
  the continuity, the item the session holds and its last progress, and
  `continuity next` returns that same item again.
- **A closed or crashed session.** Its item goes back to the queue, at once
  when the session ended and after `continuity_orphan_grace` (10 minutes) when
  it only went silent, and keeps its progress and history for whoever picks
  it up.
- **A daemon restart.** Nothing is lost.

### How a run keeps going

A session normally stops when its turn ends. While a session is a member of
an active continuity, the `Stop` hook sends it back to work when it still
holds an item, when an item is ready for it, or when it should wait for other
sessions' work. To make sure this can never trap a session, each situation
holds it only once: if it stops again and nothing has changed, it is let go.
A session that needs you marks its item `blocked` with the question and goes
on with other items; when only blocked or failed items remain, it stops and
tells you.

`claude-bus continuity join --no-hold` turns the hold off for one session, and
`CLAUDE_BUS_CONTINUITY_HOLD=0` turns it off wherever it is set. Esc
interrupts a session as always.

A session that has stopped can't be woken from outside. A worker with nothing
to do therefore waits in `claude-bus continuity next <id> --wait 9m`, which
returns as soon as an item becomes ready for it.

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

- **Continuity.** Each continuity as a graph. Columns are waves, left to
  right in the order the work can happen; several items in one column run in
  parallel. Rows are the sessions doing the work, plus one row for items
  nobody has taken. Arrows are dependencies, and hovering an item highlights
  what it waits for and what waits for it. Each item shows its state, its
  holder, the latest progress and how long it took. The bar above the graph
  shows the overall progress. Click an item for its detail, result and full
  history, and to reassign, skip, retry or force-release it. You can add
  items, and pause, resume or cancel the run.
- **Where.** Each live session, grouped by host. The macOS host and every
  devcontainer (`CLAUDE_BUS_HOST=devc:<name>`) get a card each. A session
  shows its label, project, branch, cwd, status line, the continuity item it
  is working on, the leases it holds or waits for, the areas it claimed with `owner/` notes, and its channels.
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
| `claude-bus continuity create [id] [--title] [--goal] [--channel] [--plan file\|-]` | Create a continuity from a plan and join it. |
| `claude-bus continuity list [--all] [--channel]` | List continuities. |
| `claude-bus continuity show [id] [--log N]` | Show the queue by wave, with owners and progress. |
| `claude-bus continuity next [id] [--wait d] [--item k]` | Claim the next ready item, or get back the one already held. Exits 3 when nothing is ready yet, 4 when all is done, 5 when paused or cancelled, 6 when stalled. |
| `claude-bus continuity progress <id> <item> <text...> [--pct n]` | Record progress on the held item. |
| `claude-bus continuity done\|fail\|block\|release\|skip <id> <item> [text...]` | Close work on an item. |
| `claude-bus continuity add <id> <title...> [--id] [--detail] [--after ids] [--assign who] [--plan file\|-]` | Add items. |
| `claude-bus continuity edit\|retry\|rm <id> <item> ...` | Change, requeue or remove an item. |
| `claude-bus continuity join\|leave [id]` | Become or stop being a worker (`join --no-hold`: no Stop hold). |
| `claude-bus continuity pause\|resume\|cancel [id] [note...]` | Stop and restart the run. |
| `claude-bus continuity log <id> [item] [-n 50]` | History of a continuity or one item. |
| `claude-bus continuity delete <id>` | Delete a continuity and its history. |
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
| `CLAUDE_BUS_KEEPALIVE` | `0` stops the plugin's MCP bridge from heartbeating an idle session. |
| `CLAUDE_BUS_WAKE` | What wakes an idle session: `attention` (default: requests and messages addressed to it), `all` (any message on its channels) or `off` (no watcher). |
| `CLAUDE_BUS_WATCH_MAX` | Watcher lifetime before its "nothing to do" wake, at most 23h55m (the default). |
| `CLAUDE_BUS_CONTINUITY_HOLD` | `0` keeps the Stop hook from holding sessions that work on a continuity. |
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
continuity_orphan_grace = "10m"  # a silent session keeps its continuity item this long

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
| `SessionStart` | Registers the session with its id, cwd, branch, host and `.bus.toml` channels. Injects a digest of at most 60 lines as `additionalContext`: the session's id and label, live peers, unread messages (the last 15), `heavy` holders, `owner/` and `decision/` notes, and the open continuities with the item the session holds. Also fires on `/clear`, `/compact` and resume, so the model always knows its current id. |
| `UserPromptSubmit` | Sends a heartbeat. Injects new messages, if there are any, and prints nothing otherwise. Lease churn events are left out. |
| `PostToolUse` | Throttled: it contacts the bus at most every 5s and sends a heartbeat every 20s. Injects requests and messages that mention this session. A direct mention gets through immediately; other requests get through at most once a minute. Once a minute it also checks the continuity item the session holds, and reminds the session to record progress after 10 minutes without any. |
| `Stop` | Sends a heartbeat. If the session is a member of an active continuity that still has work for it, returns `{"decision": "block", "reason": ...}` so the session carries on, once per situation. |
| `Watch` (on `SessionStart`, `UserPromptSubmit` and `Stop`) | The session's bus listener, an `asyncRewake` hook. It runs in the background and waits for a request or a message addressed to the session. When one arrives it marks it read, prints it to stderr and exits 2, which wakes Claude, even when the session is idle. The turn that follows ends with `Stop`, which starts the next watcher. Each start replaces the previous watcher, so a session has exactly one. It exits quietly on `SessionEnd` and when Claude Code is gone. After 24 hours without a message it wakes the session once with a "nothing to do" note so that it re-arms. `CLAUDE_BUS_WAKE` sets what wakes a session. |
| `SessionEnd` | Ends the session, releases its leases and posts `left`. |

Because the watcher is a hook, the model never has to start a listener or
remember to restart it. Before the watcher existed, sessions ran their own
`claude-bus wait` in the background. That broke whenever the model forgot to
start a new one after a message, which happened most often after a
compaction.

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
- **Continuity state is server-side.** The queue, the claims and the log live
  in SQLite. A session keeps nothing it would lose on compaction; `next` is
  idempotent and returns the held item, so "what was I doing" always has an
  answer.
- **One item per session.** `next` returns the item a session already holds
  instead of a second one. Parallelism comes from more sessions, not from one
  session hoarding items.
- **Claim order.** A session's own interrupted item first, then items assigned
  to it, then anyone's interrupted item, then the first unassigned ready item
  in plan order. Started work is finished before new work begins.
- **Orphaned items.** An item returns to the queue at once when its session
  ends, but only after `continuity_orphan_grace` when the session just stops
  heartbeating, because a long tool call looks the same as a dead session. A
  session whose item was requeued and not yet taken gets it back by reporting
  progress on it.
- **Stop hold.** The daemon gives each session a token that describes its
  situation in a continuity (the items it holds and when they last changed,
  or the items it could claim, or the revision it waits on). The Stop hook
  holds a session only when the token differs from the one it last held it
  for. That bounds the hold without a counter and without guessing whether
  the model is stuck.
- **Continuity chatter.** Progress, claim and membership events are posted for
  the dashboard and the log but left out of injected context. Results,
  failures, blocks, plan changes, pause and resume are injected.
- **Lease events** are posted, as the brief asks, but the hooks leave them out
  of injected context. They are high-churn, and the current holders are shown
  in the digest.
- **Presence.** With the plugin, the MCP bridge process that Claude Code
  starts for each session heartbeats every 25 seconds, so a session stays
  live for as long as Claude Code runs, also while it sits idle
  (`CLAUDE_BUS_KEEPALIVE=0` turns this off). With `install-hooks` only tool
  calls and prompts heartbeat, so an idle session expires after
  `presence_ttl`. Expiry ends the session and releases its leases. The next
  heartbeat brings an expired session back with its label and channels, which
  covers a laptop that slept. A session that ended explicitly stays ended.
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
