package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/store"
)

const e2ePlan = `{"id":"run","title":"Ship the feature","goal":"feature live, tests green","items":[
 {"id":"design","title":"Design it","detail":"write the decision note"},
 {"id":"build","title":"Build it","deps":["design"]},
 {"id":"docs","title":"Document it","deps":["design"]},
 {"id":"verify","title":"Verify it","deps":["build","docs"]}]}`

// cli runs the binary as session and returns stdout and the exit code.
func (e *env) cli(t *testing.T, session, stdin string, args ...string) (string, int) {
	t.Helper()
	c := e.cmd(append([]string{"--session", session}, args...)...)
	c.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	err := c.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	if code == 1 {
		t.Fatalf("claude-bus %s failed: %s", strings.Join(args, " "), errb.String())
	}
	return out.String(), code
}

// A whole run through the CLI: plan, parallel work in two sessions, progress,
// pause and resume, and the exit codes scripts and skills rely on.
func TestContinuityCLI(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	for _, id := range []string{"sess-A", "sess-B"} {
		if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: id, Label: strings.ToLower(id[5:]), Project: "demo", Host: "host", Channels: []string{"global", "proj:demo"}}); err != nil {
			t.Fatal(err)
		}
	}
	out, code := e.cli(t, "sess-A", e2ePlan, "continuity", "create", "--plan", "-")
	if code != 0 || !strings.Contains(out, "created continuity run on proj:demo with 4 items") || !strings.Contains(out, "wave 3") {
		t.Fatalf("create: %d %s", code, out)
	}
	// The id may be left out while only one continuity is open.
	out, code = e.cli(t, "sess-A", "", "continuity", "next")
	if code != 0 || !strings.Contains(out, `CLAIMED design "Design it"`) || !strings.Contains(out, "write the decision note") {
		t.Fatalf("next A: %d %s", code, out)
	}
	if out, code = e.cli(t, "sess-B", "", "continuity", "next", "run"); code != exitContWaiting || !strings.Contains(out, "WAITING") || !strings.Contains(out, "in progress: design") {
		t.Fatalf("next B early: %d %s", code, out)
	}
	e.cli(t, "sess-A", "", "continuity", "progress", "run", "design", "--pct", "50", "half", "way")
	if out, _ = e.cli(t, "sess-A", "", "continuity", "done", "run", "design", "use", "cursor", "pagination"); !strings.Contains(out, "1/4 done, 2 ready") {
		t.Fatalf("done: %s", out)
	}
	outA, _ := e.cli(t, "sess-A", "", "continuity", "next", "run")
	outB, _ := e.cli(t, "sess-B", "", "continuity", "next", "run", "--wait", "2s")
	if !strings.Contains(outA, "CLAIMED build") || !strings.Contains(outB, "CLAIMED docs") || !strings.Contains(outB, "use cursor pagination") {
		t.Fatalf("parallel: %s\n%s", outA, outB)
	}
	// Work found along the way joins the queue, for a specific session.
	if out, _ = e.cli(t, "sess-A", "", "continuity", "add", "run", "--id", "perf", "--after", "build", "--assign", "@b", "Benchmark", "it"); !strings.Contains(out, `added perf "Benchmark it" (waits for build)`) {
		t.Fatalf("add: %s", out)
	}
	// Pause: nothing new is handed out; a checkpoint keeps the state for later.
	e.cli(t, "sess-A", "", "continuity", "pause", "run", "user", "is", "away")
	if out, code = e.cli(t, "sess-A", "", "continuity", "next", "run"); code != exitContStopped || !strings.Contains(out, "PAUSED") {
		t.Fatalf("next while paused: %d %s", code, out)
	}
	e.cli(t, "sess-A", "", "continuity", "release", "run", "build", "handler", "written;", "tests", "missing")
	e.cli(t, "sess-B", "", "continuity", "done", "run", "docs", "README updated")
	e.cli(t, "sess-B", "", "continuity", "resume", "run")
	// After the resume A gets its own item back with the checkpoint.
	out, code = e.cli(t, "sess-A", "", "continuity", "next", "run")
	if code != 0 || !strings.Contains(out, "CLAIMED build") || !strings.Contains(out, "handler written; tests missing") || !strings.Contains(out, "history of this item") {
		t.Fatalf("resume: %d %s", code, out)
	}
	e.cli(t, "sess-A", "", "continuity", "done", "run", "build")
	if out, _ = e.cli(t, "sess-A", "", "continuity", "next", "run"); !strings.Contains(out, "CLAIMED verify") {
		t.Fatalf("A must not get b's item: %s", out)
	}
	if out, _ = e.cli(t, "sess-B", "", "continuity", "next", "run"); !strings.Contains(out, "CLAIMED perf") {
		t.Fatalf("B: %s", out)
	}
	e.cli(t, "sess-B", "", "continuity", "fail", "run", "perf", "no", "benchmark", "harness")
	e.cli(t, "sess-A", "", "continuity", "done", "run", "verify", "all", "green")
	if out, code = e.cli(t, "sess-A", "", "continuity", "next", "run"); code != exitContStalled {
		t.Fatalf("stalled on the failed item: %d %s", code, out)
	}
	out, _ = e.cli(t, "sess-A", "", "continuity", "show", "run", "--log", "50")
	for _, want := range []string{"ACTIVE", "4/5 done, 1 failed", "✗ perf", "failed by b: no benchmark harness", "members: a (live), b (live)", "paused", "resumed"} {
		if !strings.Contains(out, want) {
			t.Errorf("show misses %q:\n%s", want, out)
		}
	}
	e.cli(t, "sess-A", "", "continuity", "skip", "run", "perf", "not", "needed")
	if out, code = e.cli(t, "sess-A", "", "continuity", "next", "run"); code != exitContDone {
		t.Fatalf("done: %d %s", code, out)
	}
	if out, _ = e.cli(t, "sess-A", "", "continuity", "list", "--all"); !strings.Contains(out, "run") || !strings.Contains(out, "done") {
		t.Fatalf("list: %s", out)
	}

	// The dashboard gets the queue with waves, owners and members.
	var ov bus.Overview
	if err := e.cl.Do(ctx, http.MethodGet, "/v1/overview?history=1h", nil, &ov); err != nil {
		t.Fatal(err)
	}
	if len(ov.Continuities) != 1 || ov.Continuities[0].Status != store.ContinuityDone || len(ov.Continuities[0].Items) != 5 || len(ov.Continuities[0].Members) != 2 {
		t.Fatalf("overview continuities: %+v", ov.Continuities)
	}
	for _, it := range ov.Continuities[0].Items {
		if it.ID == "verify" && (it.Wave != 2 || it.OwnerLabel != "a") {
			t.Fatalf("verify item %+v", it)
		}
	}
}

func (e *env) stopHook(t *testing.T, session, stateDir string, extraEnv ...string) (decision, reason string) {
	t.Helper()
	c := e.cmd("hook", "Stop")
	c.Env = append(c.Env, "CLAUDE_BUS_LOG_DIR="+stateDir, "CLAUDE_BUS_HOST=host")
	c.Env = append(c.Env, extraEnv...)
	c.Stdin = strings.NewReader(`{"session_id":"` + session + `","cwd":"` + t.TempDir() + `","hook_event_name":"Stop"}`)
	out, err := c.Output()
	if err != nil {
		t.Fatalf("Stop hook: %v", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return "", ""
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out, &top); err != nil {
		t.Fatalf("Stop output is not JSON: %s", out)
	}
	for k := range top {
		if k != "decision" && k != "reason" {
			t.Fatalf("Stop output has unexpected key %q: %s", k, out)
		}
	}
	_ = json.Unmarshal(top["decision"], &decision)
	_ = json.Unmarshal(top["reason"], &reason)
	return decision, reason
}

// The hooks keep an autonomous run going: the digest tells a (re)started
// session where it is, and Stop holds a member that still has work, once per
// situation so it can never trap a session.
func TestContinuityHooks(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	repo := t.TempDir()
	in := map[string]any{"session_id": "me-12345678", "cwd": repo, "hook_event_name": "SessionStart", "source": "startup"}
	e.hook(t, "SessionStart", in)
	state := t.TempDir()
	if d, _ := e.stopHook(t, "me-12345678", state); d != "" {
		t.Fatalf("Stop without a continuity must stay silent, got %q", d)
	}
	if _, err := e.cl.ContinuityCreate(ctx, bus.ContinuityCreateRequest{ID: "run", Title: "Ship it", Session: "me-12345678", Channel: "x:run",
		Items: []bus.ItemSpec{{ID: "one", Title: "First step"}, {ID: "two", Title: "Second step", Deps: []string{"one"}}}}); err != nil {
		t.Fatal(err)
	}
	// Ready work: held once, then free to stop if nothing changed.
	d, reason := e.stopHook(t, "me-12345678", state)
	if d != "block" || !strings.Contains(reason, "continuity next run") || !strings.Contains(reason, "one") {
		t.Fatalf("Stop with ready work: %q %q", d, reason)
	}
	if d, _ := e.stopHook(t, "me-12345678", state); d != "" {
		t.Fatal("Stop held twice for the same situation")
	}
	if _, err := e.cl.ContinuityNext(ctx, "run", bus.NextRequest{Session: "me-12345678"}); err != nil {
		t.Fatal(err)
	}
	if d, reason = e.stopHook(t, "me-12345678", state); d != "block" || !strings.Contains(reason, `You still hold one "First step"`) {
		t.Fatalf("Stop while holding: %q %q", d, reason)
	}
	if d, _ := e.stopHook(t, "me-12345678", state); d != "" {
		t.Fatal("Stop held twice while holding without progress")
	}
	// Progress is a new situation.
	if _, err := e.cl.ContinuityProgress(ctx, "run", "one", "me-12345678", "half way there", 50); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.stopHook(t, "me-12345678", state); d != "block" {
		t.Fatal("Stop not held after progress")
	}
	if d, _ := e.stopHook(t, "me-12345678", t.TempDir(), "CLAUDE_BUS_CONTINUITY_HOLD=0"); d != "" {
		t.Fatal("CLAUDE_BUS_CONTINUITY_HOLD=0 ignored")
	}

	// After a compaction or restart the digest says where the session is.
	in["source"] = "compact"
	digest, _ := e.hook(t, "SessionStart", in)
	for _, want := range []string{"Continuity run (active, you are a member)", `you hold one "First step"`, "half way there", "claude-bus continuity next run", "x:run"} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest misses %q:\n%s", want, digest)
		}
	}

	// Paused: no hold, and the digest says so.
	if _, err := e.cl.ContinuitySetStatus(ctx, "run", "human:me", store.ContinuityPaused, ""); err != nil {
		t.Fatal(err)
	}
	if d, _ := e.stopHook(t, "me-12345678", t.TempDir()); d != "" {
		t.Fatal("Stop held while paused")
	}
	// The pause reaches the working session on its next tool call.
	in["hook_event_name"] = "PostToolUse"
	if out, _ := e.hook(t, "PostToolUse", in); !strings.Contains(out, "PAUSED") || !strings.Contains(out, "continuity release run") {
		t.Fatalf("pause not delivered: %q", out)
	}
	// SessionEnd returns the held item to the queue.
	in["hook_event_name"] = "SessionEnd"
	in["reason"] = "logout"
	e.hook(t, "SessionEnd", in)
	e.svc.Reap(ctx)
	v, err := e.cl.ContinuityGet(ctx, "run", 0)
	if err != nil || v.Items[0].Status != store.ItemPending || v.Items[0].Progress != "half way there" {
		t.Fatalf("after SessionEnd: %v %+v", err, v.Items[0])
	}
}

func TestContinuityMCP(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: "sess-A", Label: "a", Project: "demo", Host: "host", Channels: []string{"global", "proj:demo"}}); err != nil {
		t.Fatal(err)
	}
	cs, err := mcpConnect(t, e, map[string]string{"Authorization": "Bearer " + testToken, "X-Claude-Bus-Host": "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	out, isErr := callText(t, cs, "bus_continuity_create", map[string]any{"title": "Ship it", "id": "run",
		"items": []map[string]any{{"id": "one", "title": "First"}, {"id": "two", "title": "Second", "deps": []string{"one"}}}})
	if isErr || !strings.Contains(out, "run [active] on proj:demo") {
		t.Fatalf("create: %s", out)
	}
	if out, _ = callText(t, cs, "bus_continuity_next", map[string]any{"continuity": "run"}); !strings.HasPrefix(out, "claimed: item one") {
		t.Fatalf("next: %s", out)
	}
	if out, isErr = callText(t, cs, "bus_continuity_progress", map[string]any{"continuity": "run", "item": "one", "text": "working"}); isErr {
		t.Fatal(out)
	}
	if out, _ = callText(t, cs, "bus_continuity_finish", map[string]any{"continuity": "run", "item": "one", "outcome": "done", "text": "ok"}); !strings.Contains(out, "1/2 done") {
		t.Fatalf("finish: %s", out)
	}
	if out, _ = callText(t, cs, "bus_continuity_add", map[string]any{"continuity": "run", "items": []map[string]any{{"title": "Third", "deps": []string{"two"}}}}); !strings.Contains(out, "added i1") {
		t.Fatalf("add: %s", out)
	}
	if out, _ = callText(t, cs, "bus_continuity_show", map[string]any{"continuity": "run"}); !strings.Contains(out, "- two (wave 2, ready) Second | after one") {
		t.Fatalf("show: %s", out)
	}
	if out, _ = callText(t, cs, "bus_continuity_set_status", map[string]any{"continuity": "run", "status": "paused"}); !strings.Contains(out, "run is paused") {
		t.Fatalf("pause: %s", out)
	}
	if out, _ = callText(t, cs, "bus_continuity_next", map[string]any{"continuity": "run"}); !strings.HasPrefix(out, "paused") {
		t.Fatalf("next paused: %s", out)
	}
	if out, _ = callText(t, cs, "bus_continuity_list", map[string]any{}); !strings.Contains(out, "run [paused]") {
		t.Fatalf("list: %s", out)
	}
}
