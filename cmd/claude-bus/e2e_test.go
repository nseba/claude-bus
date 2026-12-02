package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/daemon"
	"github.com/nseba/claude-bus/internal/store"
)

var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "claude-bus-e2e")
	if err != nil {
		panic(err)
	}
	binPath = filepath.Join(dir, "claude-bus")
	out, err := exec.Command("go", "build", "-o", binPath, ".").CombinedOutput()
	if err != nil {
		fmt.Fprintf(os.Stderr, "build: %v\n%s", err, out)
		os.Exit(1)
	}
	// Warm up: the first exec of a fresh binary on macOS is slow (code-signing checks),
	// which would skew arrival order in the FIFO test.
	_ = exec.Command(binPath, "--version").Run()
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

const testToken = "test-token"

type env struct {
	t   *testing.T
	svc *bus.Service
	srv *httptest.Server
	cl  *client.Client
}

func startBus(t *testing.T, mut ...func(*config.Daemon)) *env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultDaemon()
	cfg.ReaperTick.Duration = 200 * time.Millisecond
	for _, m := range mut {
		m(&cfg)
	}
	svc, err := bus.New(st, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	svc.Start()
	srv := httptest.NewServer(daemon.Handler(svc, testToken))
	t.Cleanup(func() { srv.Close(); svc.Stop(); st.Close() })
	return &env{t: t, svc: svc, srv: srv, cl: &client.Client{BaseURL: srv.URL, Token: testToken, HTTP: &http.Client{}}}
}

func (e *env) cmd(args ...string) *exec.Cmd {
	c := exec.Command(binPath, args...)
	c.Env = append(os.Environ(), "CLAUDE_BUS_URL="+e.srv.URL, "CLAUDE_BUS_TOKEN="+testToken, "CLAUDE_BUS_SESSION=", "CLAUDE_CODE_SESSION_ID=")
	return c
}

// Acceptance 3: capacity 2, five concurrent runs of a 1s command: never more
// than 2 at once, FIFO, total ≈ 3s.
func TestRunCapacityFIFO(t *testing.T) {
	e := startBus(t)
	dir := t.TempDir()
	running := filepath.Join(dir, "running")
	if err := os.Mkdir(running, 0o755); err != nil {
		t.Fatal(err)
	}
	orderFile := filepath.Join(dir, "order")
	maxFile := filepath.Join(dir, "max")
	// Each job: mark itself running, record how many are running, record start order, sleep 1s.
	script := `mkdir "$R/$ID"; ls "$R" | wc -l >> "$M"; echo "$ID" >> "$O"; sleep 1; rmdir "$R/$ID"`
	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := 0; i < 5; i++ {
		c := e.cmd("run", "--lease", "heavy", "--session", fmt.Sprintf("job%d", i), "-q", "--", "sh", "-c", script)
		c.Env = append(c.Env, "R="+running, "M="+maxFile, "O="+orderFile, fmt.Sprintf("ID=%d", i))
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(i int) { defer wg.Done(); errs[i] = c.Wait() }(i)
		time.Sleep(250 * time.Millisecond) // deterministic arrival order
	}
	wg.Wait()
	total := time.Since(start)
	for i, err := range errs {
		if err != nil {
			t.Fatalf("job %d: %v", i, err)
		}
	}
	counts, _ := os.ReadFile(maxFile)
	for _, l := range strings.Fields(string(counts)) {
		if l != "1" && l != "2" {
			t.Fatalf("observed %s concurrent jobs: %q", l, counts)
		}
	}
	order, _ := os.ReadFile(orderFile)
	// Jobs 0 and 1 are granted immediately and race to write; the queued
	// ones must start strictly in arrival order.
	got := strings.Join(strings.Fields(string(order)), "")
	if len(got) != 5 || !strings.ContainsAny(got[:2], "0") || !strings.ContainsAny(got[:2], "1") || got[2:] != "234" {
		t.Fatalf("start order %q, want FIFO {01}234", got)
	}
	// 3 waves of 1s plus 0.6s of staggered arrivals and process overhead.
	if total < 2900*time.Millisecond || total > 4500*time.Millisecond {
		t.Fatalf("total %v, want ≈3s", total)
	}
	t.Logf("5 jobs, capacity 2: total %v", total.Round(10*time.Millisecond))
}

// Acceptance 4: SIGKILL a lease holder; the lease is reclaimed within ttl + reaper tick.
func TestRunSIGKILLReclaimed(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: "watcher", Channels: []string{"global"}}); err != nil {
		t.Fatal(err)
	}
	_, _ = e.cl.Read(ctx, bus.ReadRequest{Session: "watcher"})

	c := e.cmd("run", "--lease", "heavy", "--ttl", "1s", "--session", "victim", "-q", "--", "sleep", "30")
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // so we can clean up the orphaned sleep
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	// wait until held
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, _ := e.cl.Status(ctx, "heavy")
		if len(st) == 1 && len(st[0].Holders) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("never acquired")
		}
		time.Sleep(50 * time.Millisecond)
	}
	// Let it renew at least once, proving renewals keep it alive past the TTL.
	time.Sleep(1500 * time.Millisecond)
	if st, _ := e.cl.Status(ctx, "heavy"); len(st[0].Holders) != 1 {
		t.Fatal("lease not kept alive by renewals")
	}
	killed := time.Now()
	_ = c.Process.Signal(syscall.SIGKILL)
	_ = c.Wait()

	limit := 1*time.Second + 200*time.Millisecond + 500*time.Millisecond // ttl + tick + slack
	var released time.Duration
	for time.Since(killed) < 5*time.Second && released == 0 {
		ms, _ := e.cl.Wait(ctx, bus.ReadRequest{Session: "watcher", Channels: []string{"global"}}, time.Second)
		for _, m := range ms {
			if strings.Contains(m.Body, "lease heavy expired") {
				released = time.Since(killed)
			}
		}
	}
	if released == 0 {
		t.Fatal("no expiry event")
	}
	if released > limit {
		t.Fatalf("reclaimed after %v, limit %v", released, limit)
	}
	t.Logf("lease reclaimed %v after SIGKILL", released.Round(10*time.Millisecond))
}

func TestRunPropagatesExitCodeAndReleases(t *testing.T) {
	e := startBus(t)
	c := e.cmd("run", "--lease", "x:test/lock", "-q", "--", "sh", "-c", "exit 7")
	err := c.Run()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 7 {
		t.Fatalf("exit: %v", err)
	}
	st, _ := e.cl.Status(context.Background(), "x:test/lock")
	if len(st[0].Holders) != 0 {
		t.Fatal("lease not released")
	}
}

func TestRunSignalForwarded(t *testing.T) {
	e := startBus(t)
	c := e.cmd("run", "--lease", "heavy", "-q", "--", "sleep", "30")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)
	_ = c.Process.Signal(syscall.SIGTERM)
	err := c.Wait()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 128+15 {
		t.Fatalf("exit: %v", err)
	}
	st, _ := e.cl.Status(context.Background(), "heavy")
	if len(st[0].Holders) != 0 {
		t.Fatal("lease not released after signal")
	}
}

func TestRunBusDown(t *testing.T) {
	c := exec.Command(binPath, "run", "--lease", "heavy", "-q", "--", "true")
	c.Env = append(os.Environ(), "CLAUDE_BUS_URL=http://127.0.0.1:1", "CLAUDE_BUS_TOKEN=x")
	if err := c.Run(); err != nil {
		t.Fatalf("default should run: %v", err)
	}
	c = exec.Command(binPath, "run", "--lease", "heavy", "--on-unavailable=fail", "-q", "--", "true")
	c.Env = append(os.Environ(), "CLAUDE_BUS_URL=http://127.0.0.1:1", "CLAUDE_BUS_TOKEN=x")
	err := c.Run()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != exitUnavailable {
		t.Fatalf("fail mode: %v", err)
	}
}

// Acceptance 9 (REST part): missing or wrong token → 401.
func TestAuthREST(t *testing.T) {
	e := startBus(t)
	for _, tok := range []string{"", "wrong"} {
		req, _ := http.NewRequest("GET", e.srv.URL+"/v1/who", nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("token %q: %d", tok, resp.StatusCode)
		}
	}
	resp, _ := http.Get(e.srv.URL + "/v1/health")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("health: %d", resp.StatusCode)
	}
}

func TestCLIPostReadNote(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	for _, id := range []string{"A", "B"} {
		if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: id, Channels: []string{"proj:x"}}); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = e.cl.Read(ctx, bus.ReadRequest{Session: "B"})
	if out, err := e.cmd("post", "--session", "A", "proj:x", "hello", "world").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	out, err := e.cmd("read", "--session", "B", "proj:x").Output()
	if err != nil || !strings.Contains(string(out), "hello world") {
		t.Fatalf("read: %v %s", err, out)
	}
	if out, err := e.cmd("note", "set", "--session", "A", "--if-version", "0", "proj:x/owner/api", "A owns it").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	out, err = e.cmd("note", "set", "--session", "B", "--if-version", "0", "proj:x/owner/api", "mine").CombinedOutput()
	if err == nil || !strings.Contains(string(out), "already exists") {
		t.Fatalf("expected conflict: %v %s", err, out)
	}
}

func TestCLIWaitLogAndLabel(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: "A", Channels: []string{"proj:x"}}); err != nil {
		t.Fatal(err)
	}
	// Session registered by the hook with CLAUDE_BUS_LABEL gets that label.
	b, _ := json.Marshal(map[string]any{"session_id": "B-session", "cwd": t.TempDir(), "hook_event_name": "SessionStart", "source": "startup"})
	hc := e.cmd("hook", "SessionStart")
	hc.Stdin = strings.NewReader(string(b))
	hc.Env = append(hc.Env, "CLAUDE_BUS_LABEL=dc", "CLAUDE_BUS_LOG_DIR="+t.TempDir())
	if out, err := hc.Output(); err != nil || !strings.Contains(string(out), "you are dc") {
		t.Fatalf("label: %v %s", err, out)
	}
	_ = e.svc.Join(ctx, "B-session", "proj:x")
	_, _ = e.cl.Read(ctx, bus.ReadRequest{Session: "B-session", Channels: []string{"proj:x"}}) // drain backlog

	// wait times out with exit 3
	c := e.cmd("wait", "--session", "B-session", "--timeout", "300ms", "proj:x")
	if err := c.Run(); err == nil {
		t.Fatal("expected exit 3")
	} else if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 3 {
		t.Fatalf("wait timeout: %v", err)
	}
	// wait returns when a message arrives
	go func() {
		time.Sleep(300 * time.Millisecond)
		_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:x", Session: "A", Body: "@dc please rebase"})
	}()
	out, err := e.cmd("wait", "--session", "B-session", "--timeout", "5s", "proj:x").Output()
	if err != nil || !strings.Contains(string(out), "@dc please rebase") {
		t.Fatalf("wait: %v %s", err, out)
	}
	// the mention counts as attention for the "dc" label
	_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:x", Session: "A", Body: "@dc second"})
	att, _ := e.cl.Read(ctx, bus.ReadRequest{Session: "B-session", Attention: true})
	if len(att) != 1 {
		t.Fatalf("attention: %+v", att)
	}
	// log shows history regardless of cursors
	out, err = e.cmd("log", "--session", "B-session", "-n", "5", "proj:x").Output()
	if err != nil || !strings.Contains(string(out), "please rebase") || !strings.Contains(string(out), "second") {
		t.Fatalf("log: %v %s", err, out)
	}
}
