package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nseba/claude-bus/internal/bus"
)

type watcher struct {
	cmd    *exec.Cmd
	stderr *bytes.Buffer
	done   chan int
}

// startWatch runs `claude-bus hook Watch` the way Claude Code runs an
// asyncRewake hook: in the background, hook JSON on stdin.
func (e *env) startWatch(t *testing.T, session, event, logDir string, extraEnv ...string) *watcher {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"session_id": session, "cwd": t.TempDir(), "hook_event_name": event})
	c := e.cmd("hook", "Watch")
	c.Stdin = bytes.NewReader(b)
	c.Env = append(c.Env, "CLAUDE_BUS_LOG_DIR="+logDir, "CLAUDE_BUS_HOST=host", "CLAUDE_BUS_WATCH_POLL=300ms")
	c.Env = append(c.Env, extraEnv...)
	w := &watcher{cmd: c, stderr: &bytes.Buffer{}, done: make(chan int, 1)}
	var stdout bytes.Buffer
	c.Stdout, c.Stderr = &stdout, w.stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		err := c.Wait()
		code := 0
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		}
		if stdout.Len() > 0 {
			code = -1 // a watcher never writes to stdout
		}
		w.done <- code
	}()
	t.Cleanup(func() { _ = c.Process.Kill() })
	return w
}

func (w *watcher) exit(t *testing.T, within time.Duration) int {
	t.Helper()
	select {
	case code := <-w.done:
		return code
	case <-time.After(within):
		t.Fatalf("watcher still running after %v; stderr: %q", within, w.stderr.String())
		return 0
	}
}

func (w *watcher) running(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case code := <-w.done:
		t.Fatalf("watcher exited %d early; stderr: %q", code, w.stderr.String())
	case <-time.After(d):
	}
}

func TestWatchWakesOnAttentionOnly(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	me, err := e.cl.Register(ctx, bus.RegisterRequest{ID: "watch-me-1", Label: "me", Project: "demo", Channels: []string{"global", "proj:demo"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: "peer-1", Label: "peer", Project: "demo", Channels: []string{"global", "proj:demo"}}); err != nil {
		t.Fatal(err)
	}
	logDir := t.TempDir()
	w := e.startWatch(t, me.ID, "Stop", logDir)

	_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "peer-1", Body: "just chatting"})
	w.running(t, 1500*time.Millisecond) // chatter doesn't wake an idle session

	_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "peer-1", Body: "@" + me.Label + " can you review?"})
	if code := w.exit(t, 5*time.Second); code != 2 {
		t.Fatalf("exit %d, want 2; stderr %q", code, w.stderr.String())
	}
	out := w.stderr.String()
	if !strings.Contains(out, "can you review?") || strings.Contains(out, "just chatting") || !strings.Contains(out, "don't start one") {
		t.Fatalf("wake text: %q", out)
	}
	// Consumed: the next watcher doesn't wake for the same message.
	w2 := e.startWatch(t, me.ID, "Stop", logDir)
	w2.running(t, 1500*time.Millisecond)

	// CLAUDE_BUS_WAKE=all wakes on chatter too: the earlier chatter is
	// still unread on the session's normal cursor.
	w3 := e.startWatch(t, me.ID, "Stop", logDir, "CLAUDE_BUS_WAKE=all")
	if code := w2.exit(t, 3*time.Second); code != 0 {
		t.Fatalf("superseded watcher exit %d", code)
	}
	if code := w3.exit(t, 5*time.Second); code != 2 || !strings.Contains(w3.stderr.String(), "just chatting") {
		t.Fatalf("wake=all: exit %d %q", code, w3.stderr.String())
	}
}

func TestWatchSupersededAndSessionEnd(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: "watch-me-2", Label: "me2", Channels: []string{"global"}}); err != nil {
		t.Fatal(err)
	}
	logDir := t.TempDir()
	a := e.startWatch(t, "watch-me-2", "SessionStart", logDir)
	a.running(t, 700*time.Millisecond)
	b := e.startWatch(t, "watch-me-2", "UserPromptSubmit", logDir)
	if code := a.exit(t, 3*time.Second); code != 0 || a.stderr.Len() != 0 {
		t.Fatalf("older watcher: exit %d %q", code, a.stderr.String())
	}
	b.running(t, 700*time.Millisecond)

	// SessionEnd stops the live watcher quietly.
	in := map[string]any{"session_id": "watch-me-2", "cwd": t.TempDir(), "hook_event_name": "SessionEnd", "reason": "prompt_input_exit"}
	e.hook(t, "SessionEnd", in, "CLAUDE_BUS_LOG_DIR="+logDir)
	if code := b.exit(t, 3*time.Second); code != 0 || b.stderr.Len() != 0 {
		t.Fatalf("after SessionEnd: exit %d %q", code, b.stderr.String())
	}
}

func TestWatchLifetimeAndOff(t *testing.T) {
	e := startBus(t)
	if _, err := e.cl.Register(context.Background(), bus.RegisterRequest{ID: "watch-me-3", Label: "me3", Channels: []string{"global"}}); err != nil {
		t.Fatal(err)
	}
	// At the end of its lifetime it wakes the session once, so Stop re-arms it.
	w := e.startWatch(t, "watch-me-3", "Stop", t.TempDir(), "CLAUDE_BUS_WATCH_MAX=1s")
	if code := w.exit(t, 5*time.Second); code != 2 || !strings.Contains(w.stderr.String(), "nothing to do") {
		t.Fatalf("lifetime: exit %d %q", code, w.stderr.String())
	}
	off := e.startWatch(t, "watch-me-3", "Stop", t.TempDir(), "CLAUDE_BUS_WAKE=off")
	if code := off.exit(t, 2*time.Second); code != 0 {
		t.Fatalf("off: exit %d", code)
	}
	// An orphaned watcher (Claude Code gone without SessionEnd) exits.
	// The shell starts it in the background and exits, so it is reparented.
	in := t.TempDir() + "/in.json"
	_ = os.WriteFile(in, []byte(`{"session_id":"watch-me-3","hook_event_name":"Stop"}`), 0o600)
	sh := exec.Command("/bin/sh", "-c", `"$0" hook Watch <"$1" >/dev/null 2>&1 & echo $!; sleep 0.3`, binPath, in)
	sh.Env = append(e.cmd().Env, "CLAUDE_BUS_LOG_DIR="+t.TempDir(), "CLAUDE_BUS_WATCH_POLL=300ms")
	out, err := sh.Output()
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("orphaned watcher kept running")
		}
		time.Sleep(100 * time.Millisecond)
	}
}
