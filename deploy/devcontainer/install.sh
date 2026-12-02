#!/usr/bin/env bash
# Installs claude-bus inside a devcontainer and wires it into Claude Code.
# Safe to run on every container start (idempotent).
#
# Binary source, in order:
#   1. $CLAUDE_BUS_SHARE/dist/claude-bus-linux-<arch>  (host dir bind-mounted read-only;
#      default /opt/claude-bus, populated on the host by `make share`)
#   2. the GitHub release named by $CLAUDE_BUS_VERSION (default: latest)
#
# Then wires Claude Code (unless CLAUDE_BUS_SKIP_HOOKS=1):
#   CLAUDE_BUS_MODE=plugin (default when the claude CLI is present): installs
#     the session-bus plugin (hooks, MCP tools, skills) and removes any
#     install-hooks entries; falls back to install-hooks if that fails
#     (for example without network access to GitHub).
#   CLAUDE_BUS_MODE=hooks: `claude-bus install-hooks --user` only.
# CLAUDE_BUS_PLUGIN_SOURCE overrides the plugin marketplace (default nseba/claude-bus).
# Never fails the container build: problems are reported and the script exits 0.
set -uo pipefail

SHARE="${CLAUDE_BUS_SHARE:-/opt/claude-bus}"
REPO="${CLAUDE_BUS_REPO:-nseba/claude-bus}"
VERSION="${CLAUDE_BUS_VERSION:-latest}"

log() { printf 'claude-bus install: %s\n' "$*" >&2; }

case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) log "unsupported architecture $(uname -m)"; exit 0 ;;
esac

if [ -w /usr/local/bin ]; then
  dest=/usr/local/bin
elif command -v sudo >/dev/null 2>&1 && sudo -n true 2>/dev/null; then
  dest=/usr/local/bin
  use_sudo=1
else
  dest="$HOME/.local/bin"
  mkdir -p "$dest"
fi

tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT

src="$SHARE/dist/claude-bus-linux-$arch"
if [ -r "$src" ]; then
  cp "$src" "$tmp"
  log "using $src"
else
  if [ "$VERSION" = latest ]; then
    url="https://github.com/$REPO/releases/latest/download/claude-bus-linux-$arch"
  else
    url="https://github.com/$REPO/releases/download/$VERSION/claude-bus-linux-$arch"
  fi
  log "downloading $url"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$tmp" || { log "download failed"; exit 0; }
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$tmp" "$url" || { log "download failed"; exit 0; }
  else
    log "neither curl nor wget available"; exit 0
  fi
fi
chmod 755 "$tmp"

if [ "${use_sudo:-0}" = 1 ]; then
  sudo install -m 755 "$tmp" "$dest/claude-bus"
else
  install -m 755 "$tmp" "$dest/claude-bus"
fi
log "installed $dest/claude-bus ($("$dest/claude-bus" --version 2>/dev/null))"

# Hooks in user settings call "$HOME/.local/bin/claude-bus" so the same
# settings.json works on the host and here; make sure that path exists.
if [ "$dest" != "$HOME/.local/bin" ]; then
  mkdir -p "$HOME/.local/bin"
  ln -sfn "$dest/claude-bus" "$HOME/.local/bin/claude-bus"
fi

mode="${CLAUDE_BUS_MODE:-}"
if [ -z "$mode" ]; then
  if command -v claude >/dev/null 2>&1; then mode=plugin; else mode=hooks; fi
fi
if [ "${CLAUDE_BUS_SKIP_HOOKS:-0}" != 1 ]; then
  if [ "$mode" = plugin ] && "$dest/claude-bus" install-plugin --source "${CLAUDE_BUS_PLUGIN_SOURCE:-nseba/claude-bus}"; then
    log "session-bus plugin installed"
  else
    [ "$mode" = plugin ] && log "plugin install failed; falling back to install-hooks"
    "$dest/claude-bus" install-hooks --user || log "install-hooks failed (run it manually later)"
  fi
fi
"$dest/claude-bus" doctor || log "doctor reported problems (is the daemon running on the host?)"
exit 0
