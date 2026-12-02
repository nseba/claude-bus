package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nseba/claude-bus/internal/bus"
)

// validateHookOutput checks stdout against the Claude Code hook output schema
// for context-injecting events: a single JSON object whose only top-level keys
// are documented ones, and whose hookSpecificOutput has hookEventName equal to
// the event and a string additionalContext under the 10,000-char cap.
func validateHookOutput(t *testing.T, event string, out []byte) string {
	t.Helper()
	out = bytes.TrimSpace(out)
	if len(out) == 0 {
		return ""
	}
	allowedTop := map[string]bool{"continue": true, "stopReason": true, "suppressOutput": true, "systemMessage": true,
		"decision": true, "reason": true, "hookSpecificOutput": true}
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(out))
	if err := dec.Decode(&top); err != nil {
		t.Fatalf("%s: stdout is not a JSON object: %v\n%s", event, err, out)
	}
	if dec.More() {
		t.Fatalf("%s: trailing data after JSON", event)
	}
	for k := range top {
		if !allowedTop[k] {
			t.Fatalf("%s: unknown top-level key %q", event, k)
		}
	}
	var hso map[string]json.RawMessage
	if err := json.Unmarshal(top["hookSpecificOutput"], &hso); err != nil {
		t.Fatalf("%s: hookSpecificOutput: %v", event, err)
	}
	for k := range hso {
		if k != "hookEventName" && k != "additionalContext" {
			t.Fatalf("%s: unexpected hookSpecificOutput key %q", event, k)
		}
	}
	var name, ctx string
	if err := json.Unmarshal(hso["hookEventName"], &name); err != nil || name != event {
		t.Fatalf("hookEventName = %q, want %q", name, event)
	}
	if err := json.Unmarshal(hso["additionalContext"], &ctx); err != nil {
		t.Fatalf("%s: additionalContext not a string", event)
	}
	if len(ctx) == 0 || len(ctx) > 10000 {
		t.Fatalf("%s: additionalContext length %d", event, len(ctx))
	}
	return ctx
}

func (e *env) hook(t *testing.T, event string, in map[string]any, extraEnv ...string) (string, time.Duration) {
	t.Helper()
	b, _ := json.Marshal(in)
	c := e.cmd("hook", event)
	c.Stdin = bytes.NewReader(b)
	c.Env = append(c.Env, "CLAUDE_BUS_LOG_DIR="+t.TempDir(), "CLAUDE_BUS_HOST=host")
	c.Env = append(c.Env, extraEnv...)
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	start := time.Now()
	if err := c.Run(); err != nil {
		t.Fatalf("hook %s exited non-zero: %v %s", event, err, stderr.String())
	}
	if stderr.Len() > 0 {
		t.Fatalf("hook %s wrote to stderr: %s", event, stderr.String())
	}
	return validateHookOutput(t, event, stdout.Bytes()), time.Since(start)
}

// Acceptance 7: daemon down → exit 0 within 300ms and print nothing.
func TestHooksDaemonDown(t *testing.T) {
	logDir := t.TempDir()
	for _, ev := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse", "Stop", "SessionEnd"} {
		c := exec.Command(binPath, "hook", ev)
		c.Env = append(os.Environ(), "CLAUDE_BUS_URL=http://127.0.0.1:1", "CLAUDE_BUS_TOKEN=x", "CLAUDE_BUS_LOG_DIR="+logDir)
		c.Stdin = strings.NewReader(fmt.Sprintf(`{"session_id":"s1","cwd":%q,"hook_event_name":%q,"source":"startup"}`, t.TempDir(), ev))
		var out bytes.Buffer
		c.Stdout, c.Stderr = &out, &out
		start := time.Now()
		err := c.Run()
		d := time.Since(start)
		if err != nil || out.Len() != 0 || d > 300*time.Millisecond {
			t.Fatalf("%s: err=%v output=%q took=%v", ev, err, out.String(), d)
		}
		t.Logf("%s with daemon down: %v", ev, d.Round(time.Millisecond))
	}
	if b, _ := os.ReadFile(filepath.Join(logDir, "hooks.log")); !strings.Contains(string(b), "SessionStart") {
		t.Fatalf("failure not logged: %q", b)
	}
	// Garbage input also fails open.
	c := exec.Command(binPath, "hook", "SessionStart")
	c.Env = append(os.Environ(), "CLAUDE_BUS_LOG_DIR="+logDir)
	c.Stdin = strings.NewReader("not json")
	if out, err := c.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("garbage: %v %q", err, out)
	}
}

// Acceptance 8 + end-to-end hook behaviour.
func TestHooksFlow(t *testing.T) {
	e := startBus(t)
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, ".bus.toml"), []byte("project = \"demo\"\ngroups = [\"platform\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	// A peer already there, holding heavy and owning an area.
	if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: "peer-1", Label: "peer", Project: "demo", Channels: []string{"global", "proj:demo"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Acquire(ctx, bus.AcquireRequest{Resource: "heavy", Session: "peer-1", Note: "go test ./...", TTLSeconds: 60}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.NoteSet(ctx, bus.NoteSetRequest{Key: "proj:demo/owner/src/api", Value: "peer is refactoring the API", Session: "peer-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "peer-1", Body: "starting API refactor"}); err != nil {
		t.Fatal(err)
	}

	in := map[string]any{"session_id": "me-12345678", "cwd": repo, "hook_event_name": "SessionStart", "source": "startup"}
	digest, d := e.hook(t, "SessionStart", in)
	t.Logf("SessionStart took %v; digest:\n%s", d.Round(time.Millisecond), digest)
	for _, want := range []string{"me-12345678", "proj:demo", "group:platform", "peer", "Lease heavy: 1/2 held by peer (go test ./...)",
		"proj:demo/owner/src/api", "starting API refactor"} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest missing %q", want)
		}
	}
	if n := strings.Count(digest, "\n") + 1; n > 60 {
		t.Errorf("digest has %d lines", n)
	}

	// Nothing new → UserPromptSubmit prints nothing.
	in["hook_event_name"] = "UserPromptSubmit"
	if out, d := e.hook(t, "UserPromptSubmit", in); out != "" || d > time.Second {
		t.Fatalf("expected silence, got %q in %v", out, d)
	}
	_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "peer-1", Body: "API refactor merged"})
	out, _ := e.hook(t, "UserPromptSubmit", in)
	if !strings.Contains(out, "API refactor merged") {
		t.Fatalf("new message not injected: %q", out)
	}
	if out, _ := e.hook(t, "UserPromptSubmit", in); out != "" {
		t.Fatalf("message injected twice: %q", out)
	}

	// PostToolUse: direct mention is injected right away; plain chatter isn't.
	in["hook_event_name"] = "PostToolUse"
	in["tool_name"] = "Bash"
	_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "peer-1", Body: "just chatting"})
	stateDir := t.TempDir()
	if out, _ := e.hook(t, "PostToolUse", in, "CLAUDE_BUS_LOG_DIR="+stateDir); out != "" {
		t.Fatalf("chatter injected on PostToolUse: %q", out)
	}
	me, _ := e.svc.Session(ctx, "me-12345678")
	_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "peer-1", Body: "@" + me.Label + " can you review?"})
	time.Sleep(5100 * time.Millisecond) // past the PostToolUse throttle
	out, _ = e.hook(t, "PostToolUse", in, "CLAUDE_BUS_LOG_DIR="+stateDir)
	if !strings.Contains(out, "can you review?") || strings.Contains(out, "just chatting") {
		t.Fatalf("PostToolUse attention: %q", out)
	}
	// The mention is not repeated by the next UserPromptSubmit, but the chatter is.
	in["hook_event_name"] = "UserPromptSubmit"
	out, _ = e.hook(t, "UserPromptSubmit", in)
	if strings.Contains(out, "can you review?") || !strings.Contains(out, "just chatting") {
		t.Fatalf("after attention: %q", out)
	}

	// SessionEnd releases leases.
	if _, err := e.cl.Acquire(ctx, bus.AcquireRequest{Resource: "heavy", Session: "me-12345678"}); err != nil {
		t.Fatal(err)
	}
	in["hook_event_name"] = "SessionEnd"
	in["reason"] = "prompt_input_exit"
	if out, _ := e.hook(t, "SessionEnd", in); out != "" {
		t.Fatalf("SessionEnd printed %q", out)
	}
	st, _ := e.cl.Status(ctx, "heavy")
	for _, h := range st[0].Holders {
		if h.Session == "me-12345678" {
			t.Fatal("lease survived SessionEnd")
		}
	}
	who, _ := e.cl.Who(ctx, "proj:demo")
	for _, s := range who {
		if s.ID == "me-12345678" {
			t.Fatal("ended session still live")
		}
	}

	// Heartbeat after the daemon forgot the session re-registers it.
	in["hook_event_name"] = "Stop"
	e.hook(t, "Stop", in)
	if who, _ := e.cl.Who(ctx, "proj:demo"); len(who) != 2 {
		t.Fatalf("Stop did not re-register: %d live", len(who))
	}
}
