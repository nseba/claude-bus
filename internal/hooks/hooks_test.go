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
	for _, ev := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "SessionEnd"} {
		groups := h[ev].([]any)
		last := groups[len(groups)-1].(map[string]any)
		cmd := last["hooks"].([]any)[0].(map[string]any)["command"].(string)
		if cmd != "/usr/local/bin/claude-bus hook "+ev {
			t.Fatalf("%s: %q", ev, cmd)
		}
		if ev == "UserPromptSubmit" || ev == "Stop" {
			if _, ok := last["matcher"]; ok {
				t.Fatalf("%s must not have a matcher", ev)
			}
		}
	}
	s = RemoveHooks(s)
	h = s["hooks"].(map[string]any)
	if len(h) != 1 || len(h["PostToolUse"].([]any)) != 1 {
		t.Fatalf("remove: %+v", h)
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
	groups := s["hooks"].(map[string]any)["SessionStart"].([]any)
	if len(groups) != 1 {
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
