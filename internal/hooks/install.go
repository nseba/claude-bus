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

// Events we install, with their timeouts in seconds. SessionEnd's default
// budget is only 1.5s, so it gets an explicit timeout.
var installEvents = []struct {
	Event   string
	Matcher string
	Timeout int
}{
	{"SessionStart", "", 10},
	{"UserPromptSubmit", "", 5},
	{"PostToolUse", "*", 3},
	{"Stop", "", 5},
	{"SessionEnd", "", 5},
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
func HookCommand(bin, event string) string {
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

var oursRe = regexp.MustCompile(`claude-bus['"]? hook (SessionStart|UserPromptSubmit|PostToolUse|Stop|SessionEnd)\b`)

// isOurs reports whether a hook command was written by claude-bus.
func isOurs(cmd string) bool { return oursRe.MatchString(cmd) }

// MergeHooks adds our hook entries to a settings document, replacing any
// previous claude-bus entries and leaving everything else untouched.
func MergeHooks(settings map[string]any, bin string) map[string]any {
	if settings == nil {
		settings = map[string]any{}
	}
	hooks, _ := settings["hooks"].(map[string]any)
	if hooks == nil {
		hooks = map[string]any{}
	}
	for _, ev := range installEvents {
		groups, _ := hooks[ev.Event].([]any)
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
			if len(keepH) == 0 && len(hs) > 0 {
				continue // group only contained our hook
			}
			gm["hooks"] = keepH
			kept = append(kept, gm)
		}
		entry := map[string]any{
			"hooks": []any{map[string]any{"type": "command", "command": HookCommand(bin, ev.Event), "timeout": ev.Timeout}},
		}
		if ev.Matcher != "" {
			entry["matcher"] = ev.Matcher
		}
		hooks[ev.Event] = append(kept, entry)
	}
	settings["hooks"] = hooks
	return settings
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

// HasHooks reports whether a settings document already contains claude-bus
// hook entries (installed with install-hooks).
func HasHooks(settings map[string]any) bool {
	hooks, _ := settings["hooks"].(map[string]any)
	for _, v := range hooks {
		groups, _ := v.([]any)
		for _, g := range groups {
			gm, _ := g.(map[string]any)
			hs, _ := gm["hooks"].([]any)
			for _, h := range hs {
				hm, _ := h.(map[string]any)
				if c, _ := hm["command"].(string); isOurs(c) {
					return true
				}
			}
		}
	}
	return false
}
