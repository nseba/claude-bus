package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nseba/claude-bus/internal/bus"
)

type headerRT struct {
	h  map[string]string
	rt http.RoundTripper
}

func (h headerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h.h {
		r.Header.Set(k, v)
	}
	return h.rt.RoundTrip(r)
}

func mcpConnect(t *testing.T, e *env, headers map[string]string) (*sdk.ClientSession, error) {
	t.Helper()
	hc := &http.Client{Transport: headerRT{h: headers, rt: http.DefaultTransport}}
	c := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return c.Connect(ctx, &sdk.StreamableClientTransport{Endpoint: e.srv.URL + "/mcp", HTTPClient: hc, MaxRetries: -1, DisableStandaloneSSE: true}, nil)
}

func callText(t *testing.T, cs *sdk.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestMCPTools(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	for _, id := range []string{"sess-A", "sess-B"} {
		if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: id, Project: "demo", Host: "host", Channels: []string{"global", "proj:demo"}}); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = e.cl.Read(ctx, bus.ReadRequest{Session: "sess-B"})
	cs, err := mcpConnect(t, e, map[string]string{"Authorization": "Bearer " + testToken, "X-Claude-Bus-Host": "host"})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()

	tl, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"bus_who": true, "bus_post": true, "bus_read": true, "bus_wait": true, "bus_lease_acquire": true,
		"bus_lease_release": true, "bus_lease_status": true, "bus_note_get": true, "bus_note_set": true, "bus_note_list": true}
	for _, tool := range tl.Tools {
		delete(want, tool.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing tools: %v", want)
	}

	if out, _ := callText(t, cs, "bus_who", map[string]any{"channel": "proj:demo"}); !strings.Contains(out, "sess-A") {
		t.Fatalf("who: %s", out)
	}
	// Ambiguous identity (two live sessions on host) → clear error.
	if out, isErr := callText(t, cs, "bus_post", map[string]any{"channel": "proj:demo", "body": "x"}); !isErr || !strings.Contains(out, "pass `session`") {
		t.Fatalf("ambiguous post: %v %s", isErr, out)
	}
	if out, isErr := callText(t, cs, "bus_post", map[string]any{"session": "sess-A", "channel": "proj:demo", "body": "hello from mcp"}); isErr {
		t.Fatal(out)
	}
	if out, _ := callText(t, cs, "bus_read", map[string]any{"session": "sess-B"}); !strings.Contains(out, "hello from mcp") {
		t.Fatalf("read: %s", out)
	}
	// bus_wait wakes on a post.
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "sess-A", Body: "done with build"})
	}()
	start := time.Now()
	out, _ := callText(t, cs, "bus_wait", map[string]any{"session": "sess-B", "timeout_seconds": 10})
	if !strings.Contains(out, "done with build") || time.Since(start) > 2*time.Second {
		t.Fatalf("wait: %s after %v", out, time.Since(start))
	}
	out, _ = callText(t, cs, "bus_lease_acquire", map[string]any{"session": "sess-A", "resource": "proj:demo/lock/db", "ttl_seconds": 600})
	if !strings.HasPrefix(out, "granted: lease_id=") {
		t.Fatalf("acquire: %s", out)
	}
	leaseID := strings.Fields(strings.TrimPrefix(out, "granted: lease_id="))[0]
	if out, _ := callText(t, cs, "bus_lease_acquire", map[string]any{"session": "sess-B", "resource": "proj:demo/lock/db"}); !strings.Contains(out, "busy") {
		t.Fatalf("second acquire: %s", out)
	}
	if out, _ := callText(t, cs, "bus_lease_status", map[string]any{"resource": "proj:demo/lock/db"}); !strings.Contains(out, "1/1 held") {
		t.Fatalf("status: %s", out)
	}
	if out, isErr := callText(t, cs, "bus_lease_release", map[string]any{"lease_id": leaseID}); isErr {
		t.Fatal(out)
	}
	if out, isErr := callText(t, cs, "bus_note_set", map[string]any{"session": "sess-A", "key": "proj:demo/decision/transport", "value": "use gRPC", "if_version": 0}); isErr || !strings.Contains(out, "v1") {
		t.Fatalf("note set: %s", out)
	}
	if out, isErr := callText(t, cs, "bus_note_set", map[string]any{"session": "sess-B", "key": "proj:demo/decision/transport", "value": "use HTTP", "if_version": 0}); !isErr || !strings.Contains(out, "conflict") {
		t.Fatalf("note conflict: %s", out)
	}
	if out, _ := callText(t, cs, "bus_note_get", map[string]any{"key": "proj:demo/decision/transport"}); !strings.Contains(out, "use gRPC") {
		t.Fatalf("note get: %s", out)
	}
	if out, _ := callText(t, cs, "bus_note_list", map[string]any{"prefix": "proj:demo/"}); !strings.Contains(out, "decision/transport") {
		t.Fatalf("note list: %s", out)
	}
	// Single live session on a host → used automatically.
	_ = e.svc.End(ctx, "sess-B", "test")
	if out, isErr := callText(t, cs, "bus_post", map[string]any{"channel": "global", "body": "implicit identity"}); isErr {
		t.Fatalf("implicit: %s", out)
	}
}

// Acceptance 9 (MCP part).
func TestAuthMCP(t *testing.T) {
	e := startBus(t)
	for _, tok := range []string{"", "Bearer wrong"} {
		req, _ := http.NewRequest("POST", e.srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tok != "" {
			req.Header.Set("Authorization", tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("auth %q: got %d", tok, resp.StatusCode)
		}
	}
	if _, err := mcpConnect(t, e, nil); err == nil {
		t.Fatal("SDK client connected without token")
	}
}

// Containers reach the daemon as host.docker.internal; some engines deliver
// that on loopback. That must not trip DNS-rebinding protection.
func TestMCPForeignHostHeaderOnLoopback(t *testing.T) {
	e := startBus(t)
	req, _ := http.NewRequest("POST", e.srv.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`))
	req.Host = "host.docker.internal:7777"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+testToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("got %d", resp.StatusCode)
	}
	// A browser cross-origin request is refused.
	req2, _ := http.NewRequest("POST", e.srv.URL+"/mcp", strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer "+testToken)
	req2.Header.Set("Sec-Fetch-Site", "cross-site")
	req2.Header.Set("Origin", "https://evil.example")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 403 {
		t.Fatalf("cross-origin: got %d", resp2.StatusCode)
	}
}
