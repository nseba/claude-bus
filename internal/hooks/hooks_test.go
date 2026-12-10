package hooks

import (
	"strings"
	"testing"
)

func TestMergeHooksPreservesOthersAndIsIdempotent(t *testing.T) {
	s := map[string]any{
		"model": "opus",
		"hooks": map[string]any{
			"PostToolUse": []any{
				map[string]any{"matcher": "Edit", "hooks": []any{map[string]any{"type": "command", "command": "prettier"}}},
			},
		},
	}
	s = MergeHooks(s, "/usr/local/bin/claude-bus")
	s = MergeHooks(s, "/usr/local/bin/claude-bus") // twice: no duplicates
	h := s["hooks"].(map[string]any)
	post := h["PostToolUse"].([]any)
	if len(post) != 2 {
		t.Fatalf("PostToolUse groups: %d", len(post))
	}
	if s["model"] != "opus" {
		t.Fatal("unrelated setting lost")
	}
	watched := map[string]bool{"SessionStart": true, "UserPromptSubmit": true, "Stop": true}
	for _, ev := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "SessionEnd"} {
		var cmds []string
		for _, g := range h[ev].([]any) {
			gm := g.(map[string]any)
			hm := gm["hooks"].([]any)[0].(map[string]any)
			cmd := hm["command"].(string)
			if !isOurs(cmd) {
				continue
			}
			cmds = append(cmds, cmd)
			if (ev == "UserPromptSubmit" || ev == "Stop") && gm["matcher"] != nil {
				t.Fatalf("%s must not have a matcher", ev)
			}
			if strings.HasSuffix(cmd, " Watch") != (hm["asyncRewake"] == true) {
				t.Fatalf("%s: asyncRewake must be set on Watch only: %v", ev, hm)
			}
		}
		want := []string{"/usr/local/bin/claude-bus hook " + ev}
		if watched[ev] {
			want = append(want, "exec /usr/local/bin/claude-bus hook Watch")
		}
		if strings.Join(cmds, "|") != strings.Join(want, "|") {
			t.Fatalf("%s: %q, want %q", ev, cmds, want)
		}
	}
	if !HasHooks(s) || !HasHook(s, "Watch") || !HasHook(s, "Stop") {
		t.Fatal("Has*Hook")
	}
	s = RemoveHooks(s)
	h = s["hooks"].(map[string]any)
	if len(h) != 1 || len(h["PostToolUse"].([]any)) != 1 {
		t.Fatalf("remove: %+v", h)
	}
}

func TestHasWatchHookOnOlderInstall(t *testing.T) {
	old := map[string]any{"hooks": map[string]any{"Stop": []any{map[string]any{"hooks": []any{
		map[string]any{"type": "command", "command": "/x/claude-bus hook Stop"}}}}}}
	if !HasHooks(old) || HasHook(old, "Watch") {
		t.Fatal("an install-hooks from before Watch must not silence the plugin's watcher")
	}
}

func TestMergeOnlyWatch(t *testing.T) {
	s := map[string]any{"hooks": map[string]any{"Stop": []any{
		map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "other-tool"}}},
	}}}
	s = MergeHooks(MergeHooks(s, PortableBin, "Watch"), PortableBin, "Watch") // twice: no duplicates
	h := s["hooks"].(map[string]any)
	if !HasHook(s, "Watch") || HasHook(s, "Stop") || HasHook(s, "SessionStart") || h["PostToolUse"] != nil || h["SessionEnd"] != nil {
		t.Fatalf("only Watch: %v", h)
	}
	if n := len(h["Stop"].([]any)); n != 2 {
		t.Fatalf("Stop groups: %d", n)
	}
	// A full install next to it keeps a single Watch per event.
	s = MergeHooks(s, PortableBin)
	if n := len(s["hooks"].(map[string]any)["Stop"].([]any)); n != 3 {
		t.Fatalf("Stop groups after full merge: %d", n)
	}
	// And --only Watch again leaves the full install's other hooks alone.
	s = MergeHooks(s, PortableBin, "Watch")
	if !HasHook(s, "Stop") || len(s["hooks"].(map[string]any)["Stop"].([]any)) != 3 {
		t.Fatalf("only Watch dropped other hooks: %v", s["hooks"])
	}
}

func TestMergeKeepsEmptyHookListsAsArrays(t *testing.T) {
	s := map[string]any{"hooks": map[string]any{"PostToolUse": []any{map[string]any{"matcher": "Edit", "hooks": []any{}}}}}
	s = MergeHooks(s, "claude-bus")
	g := s["hooks"].(map[string]any)["PostToolUse"].([]any)[0].(map[string]any)
	if g["hooks"] == nil {
		t.Fatal("empty hooks list became null")
	}
	if _, ok := g["hooks"].([]any); !ok {
		t.Fatalf("hooks is %T", g["hooks"])
	}
}

func TestPortableHookCommand(t *testing.T) {
	c := HookCommand(PortableBin, "SessionStart")
	if c != `"$HOME/.local/bin/claude-bus" hook SessionStart 2>/dev/null || true` || !isOurs(c) {
		t.Fatal(c)
	}
	s := MergeHooks(MergeHooks(nil, "/old/abs/claude-bus"), PortableBin)
	if w := HookCommand(PortableBin, "Watch"); w != `[ -x "$HOME/.local/bin/claude-bus" ] || exit 0; exec "$HOME/.local/bin/claude-bus" hook Watch` || !isOurs(w) {
		t.Fatal(w)
	}
	groups := s["hooks"].(map[string]any)["SessionStart"].([]any)
	if len(groups) != 2 {
		t.Fatalf("switching bin left duplicates: %v", groups)
	}
}

func TestHookCommandQuoting(t *testing.T) {
	c := HookCommand("/Users/me/My Tools/claude-bus", "Stop")
	if c != "'/Users/me/My Tools/claude-bus' hook Stop" || !isOurs(c) {
		t.Fatal(c)
	}
	if !strings.Contains(HookCommand("claude-bus", "Stop"), "claude-bus hook Stop") {
		t.Fatal("bare")
	}
}
