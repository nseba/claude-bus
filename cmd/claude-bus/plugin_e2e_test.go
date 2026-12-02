package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nseba/claude-bus/internal/hooks"
)

func TestMCPStdioProxy(t *testing.T) {
	e := startBus(t)
	t.Setenv("CLAUDE_BUS_TOKEN", testToken)
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bus_lease_status","arguments":{}}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	if err := proxyMCP(strings.NewReader(in), &out, e.srv.URL+"/mcp"); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 { // the notification gets no response
		t.Fatalf("got %d lines: %s", len(lines), out.String())
	}
	var r struct {
		ID     int `json:"id"`
		Result struct {
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &r); err != nil || r.ID != 2 || len(r.Result.Content) == 0 || !strings.Contains(r.Result.Content[0].Text, "heavy") {
		t.Fatalf("tools/call: %v %s", err, lines[1])
	}

	// Unreachable daemon: requests get a JSON-RPC error instead of silence.
	out.Reset()
	if err := proxyMCP(strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`+"\n"), &out, "http://127.0.0.1:1/mcp"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"id":7`) || !strings.Contains(out.String(), "unreachable") {
		t.Fatalf("unreachable: %s", out.String())
	}
}

// The plugin's hooks stay silent when install-hooks entries exist, so a
// machine with both never runs a hook twice.
func TestPluginHookDefersToSettings(t *testing.T) {
	e := startBus(t)
	cfgDir := t.TempDir()
	run := func() string {
		c := e.cmd("hook", "--plugin", "SessionStart")
		c.Env = append(c.Env, "CLAUDE_CONFIG_DIR="+cfgDir, "CLAUDE_BUS_LOG_DIR="+t.TempDir())
		c.Dir = t.TempDir()
		c.Stdin = strings.NewReader(`{"session_id":"plug-1","hook_event_name":"SessionStart","cwd":"` + c.Dir + `","source":"startup"}`)
		out, err := c.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if out := run(); !strings.Contains(out, "claude-bus") {
		t.Fatalf("plugin hook without settings hooks should run: %q", out)
	}
	if _, err := hooks.WriteJSONFile(filepath.Join(cfgDir, "settings.json"), hooks.MergeHooks(nil, "/x/claude-bus")); err != nil {
		t.Fatal(err)
	}
	if out := run(); out != "" {
		t.Fatalf("plugin hook should defer to settings hooks, got %q", out)
	}
}

func TestPluginLauncher(t *testing.T) {
	launcher, _ := filepath.Abs("../../plugin/bin/claude-bus")
	// Missing binary: hooks are silent and succeed, other commands fail clearly.
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
	c := exec.Command(launcher, "hook", "SessionStart")
	c.Env = env
	if out, err := c.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("hook without binary: %v %q", err, out)
	}
	c = exec.Command(launcher, "who")
	c.Env = env
	if out, err := c.CombinedOutput(); err == nil || !strings.Contains(string(out), "not found") {
		t.Fatalf("who without binary: %v %q", err, out)
	}
	// CLAUDE_BUS_BIN wins.
	c = exec.Command(launcher, "--version")
	c.Env = append(env, "CLAUDE_BUS_BIN="+binPath)
	if out, err := c.CombinedOutput(); err != nil || !strings.Contains(string(out), "claude-bus") {
		t.Fatalf("with CLAUDE_BUS_BIN: %v %q", err, out)
	}
}
