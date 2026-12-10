package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Hooks we install: the event, the claude-bus hook it runs, and its timeout
// in seconds. SessionEnd's default budget is only 1.5s, so it gets an explicit
// timeout. Watch is the bus listener, an asyncRewake hook started on every
// event after which the session may sit idle (see watch.go).
var installEvents = []struct {
	Event   string
	Hook    string
	Matcher string
	Timeout int
	Rewake  bool
}{
	{"SessionStart", "SessionStart", "", 10, false},
	{"SessionStart", "Watch", "", WatchTimeout, true},
	{"UserPromptSubmit", "UserPromptSubmit", "", 5, false},
	{"UserPromptSubmit", "Watch", "", WatchTimeout, true},
	{"PostToolUse", "PostToolUse", "*", 3, false},
	{"Stop", "Stop", "", 5, false},
	{"Stop", "Watch", "", WatchTimeout, true},
	{"SessionEnd", "SessionEnd", "", 5, false},
}

// KnownHook reports whether name is a claude-bus hook install-hooks writes.
func KnownHook(name string) bool {
	for _, ev := range installEvents {
		if ev.Hook == name {
			return true
		}
	}
	return false
}

// hookMarker identifies entries we own when merging.
const hookMarker = " hook "

// PortableBin is the hook binary path written into user settings when the
// binary lives in ~/.local/bin. The shell expands $HOME where the hook runs,
// so one settings.json works on the host and in devcontainers that copy the
// host's settings (the container installs the binary at the same relative path).
const PortableBin = "$HOME/.local/bin/claude-bus"

// HookCommand returns the command line for an event. A $HOME-relative binary
// is double-quoted so it expands, and guarded so a machine without the binary
// stays silent instead of reporting a hook error.
//
// Watch has to keep its exit code and stderr (exit 2 wakes the session with
// stderr as the message), so its guard is a test instead of `|| true`.
func HookCommand(bin, event string) string {
	if event == "Watch" {
		if strings.HasPrefix(bin, "$HOME/") {
			return `[ -x "` + bin + `" ] || exit 0; exec "` + bin + `"` + hookMarker + event
		}
		return "exec " + shellQuote(bin) + hookMarker + event
	}
	if strings.HasPrefix(bin, "$HOME/") {
		return `"` + bin + `"` + hookMarker + event + " 2>/dev/null || true"
	}
	return shellQuote(bin) + hookMarker + event
}

func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\"'$`\\!*?[]{}()<>|&;#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

var oursRe = regexp.MustCompile(`claude-bus['"]? hook (SessionStart|UserPromptSubmit|PostToolUse|Stop|SessionEnd|Watch)\b`)

// isOurs reports whether a hook command was written by claude-bus.
func isOurs(cmd string) bool { return oursRe.MatchString(cmd) }

// ourHook returns the claude-bus hook a command runs ("" if it isn't ours).
func ourHook(cmd string) string {
	if m := oursRe.FindStringSubmatch(cmd); m != nil {
		return m[1]
	}
	return ""
}

// MergeHooks adds our hook entries to a settings document, replacing any
// previous claude-bus entries and leaving everything else untouched. With
// only, it installs (and replaces) just those claude-bus hooks, such as
// "Watch", and keeps the other claude-bus entries as they are.
func MergeHooks(settings map[string]any, bin string, only ...string) map[string]any {
	want := func(hook string) bool {
		if len(only) == 0 {
			return hook != ""
		}
		for _, o := range only {
			if o == hook {
				return true
			}
		}
		return false
	}
	if settings == nil {
		settings = map[string]any{}
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	stripped := map[string]bool{}
	for _, ev := range installEvents {
		if !want(ev.Hook) {
			continue
		}
		if !stripped[ev.Event] {
			stripped[ev.Event] = true
			hooks[ev.Event] = stripOurs(hooks[ev.Event], func(cmd string) bool { return want(ourHook(cmd)) })
		}
		h := map[string]any{"type": "command", "command": HookCommand(bin, ev.Hook), "timeout": ev.Timeout}
		if ev.Rewake {
			h["asyncRewake"] = true
		}
		entry := map[string]any{"hooks": []any{h}}
		if ev.Matcher != "" {
			entry["matcher"] = ev.Matcher
		}
		groups, _ := hooks[ev.Event].([]any)
		hooks[ev.Event] = append(groups, entry)
	}
	settings["hooks"] = hooks
	return settings
}

// stripOurs removes the claude-bus hooks that match from one event's groups,
// dropping groups that only held those.
func stripOurs(v any, match func(cmd string) bool) []any {
	groups, _ := v.([]any)
	var kept []any
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			kept = append(kept, g)
			continue
		}
		hs, _ := gm["hooks"].([]any)
		keepH := []any{}
		for _, h := range hs {
			hm, _ := h.(map[string]any)
			if c, _ := hm["command"].(string); hm != nil && match(c) {
				continue
			}
			keepH = append(keepH, h)
		}
		if len(keepH) == 0 && len(hs) > 0 {
			continue // group only contained our hook
		}
		gm["hooks"] = keepH
		kept = append(kept, gm)
	}
	return kept
}

// RemoveHooks strips claude-bus hook entries.
func RemoveHooks(settings map[string]any) map[string]any {
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		return settings
	}
	for ev, v := range hooks {
		groups, _ := v.([]any)
		var kept []any
		for _, g := range groups {
			gm, ok := g.(map[string]any)
			if !ok {
				kept = append(kept, g)
				continue
			}
			hs, _ := gm["hooks"].([]any)
			keepH := []any{}
			for _, h := range hs {
				hm, _ := h.(map[string]any)
				if c, _ := hm["command"].(string); hm != nil && isOurs(c) {
					continue
				}
				keepH = append(keepH, h)
			}
			if len(keepH) == 0 {
				continue
			}
			gm["hooks"] = keepH
			kept = append(kept, gm)
		}
		if len(kept) == 0 {
			delete(hooks, ev)
		} else {
			hooks[ev] = kept
		}
	}
	return settings
}

// ReadJSONFile reads a JSON object file; a missing file yields an empty map.
func ReadJSONFile(path string) (map[string]any, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return map[string]any{}, nil
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON: %w", path, err)
	}
	return m, nil
}

// WriteJSONFile backs the file up (if it exists) and writes v atomically.
// It returns the backup path ("" if there was nothing to back up).
func WriteJSONFile(path string, v any) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	backup := ""
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
		old, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		backup = fmt.Sprintf("%s.bak-%s", path, time.Now().Format("20060102-150405"))
		if err := os.WriteFile(backup, old, mode); err != nil {
			return "", err
		}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	tmp := path + ".claude-bus.tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), mode); err != nil {
		return "", err
	}
	return backup, os.Rename(tmp, path)
}

// MCPServerConfig is the HTTP MCP server entry for Claude Code. The bearer
// token is supplied by a headersHelper command so it is never written into
// Claude's config files.
func MCPServerConfig(bin, url string) map[string]any {
	return map[string]any{
		"type":          "http",
		"url":           strings.TrimRight(url, "/") + "/mcp",
		"headersHelper": shellQuote(bin) + " mcp-headers",
	}
}

// InstalledHooks lists the claude-bus hooks a settings document runs, in
// install order.
func InstalledHooks(settings map[string]any) []string {
	var out []string
	seen := map[string]bool{}
	for _, ev := range installEvents {
		if !seen[ev.Hook] && HasHook(settings, ev.Hook) {
			seen[ev.Hook] = true
			out = append(out, ev.Hook)
		}
	}
	return out
}

// HasHook reports whether a settings document has a claude-bus entry that
// runs the given hook (SessionStart, ..., Watch).
func HasHook(settings map[string]any, hook string) bool {
	return hasOurs(settings, func(cmd string) bool { return ourHook(cmd) == hook })
}

// HasHooks reports whether a settings document already contains claude-bus
// hook entries (installed with install-hooks).
func HasHooks(settings map[string]any) bool { return hasOurs(settings, isOurs) }

func hasOurs(settings map[string]any, match func(string) bool) bool {
	hooks, _ := settings["hooks"].(map[string]any)
	for _, v := range hooks {
		groups, _ := v.([]any)
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			hs, _ := gm["hooks"].([]any)
			for _, h := range hs {
				hm, _ := h.(map[string]any)
				if c, _ := hm["command"].(string); match(c) {
					return true
				}
			}
		}
	}
	return false
}
