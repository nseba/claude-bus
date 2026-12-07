package hooks

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/daemon"
	"github.com/nseba/claude-bus/internal/store"
)

// A session that holds an item and hasn't recorded progress for a while is
// reminded on a tool call, once per interval.
func TestProgressNudge(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := bus.New(st, config.DefaultDaemon(), nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(daemon.Handler(svc, "tok"))
	t.Cleanup(func() { srv.Close(); svc.Stop(); st.Close() })
	cl := &client.Client{BaseURL: srv.URL, Token: "tok", HTTP: &http.Client{}}
	ctx := context.Background()
	if _, err := cl.Register(ctx, bus.RegisterRequest{ID: "me", Label: "me", Channels: []string{"global"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.ContinuityCreate(ctx, bus.ContinuityCreateRequest{ID: "run", Title: "t", Session: "me", Items: []bus.ItemSpec{{ID: "one", Title: "First step"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.ContinuityNext(ctx, "run", bus.NextRequest{Session: "me"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	r := &Runner{Client: cl, Now: func() time.Time { return now }, StateDir: t.TempDir(), Log: &bytes.Buffer{}, Host: "host"}
	run := func() string {
		var out bytes.Buffer
		r.Run("PostToolUse", strings.NewReader(`{"session_id":"me","cwd":"/tmp","tool_name":"Bash"}`), &out)
		return out.String()
	}
	if out := run(); out != "" {
		t.Fatalf("fresh claim nudged: %s", out)
	}
	now = now.Add(11 * time.Minute)
	out := run()
	if !strings.Contains(out, "no progress recorded on one") || !strings.Contains(out, "continuity progress run one") || !strings.Contains(out, `"hookEventName":"PostToolUse"`) {
		t.Fatalf("nudge: %q", out)
	}
	now = now.Add(2 * time.Minute)
	if out := run(); out != "" {
		t.Fatalf("nudged again too soon: %s", out)
	}
	now = now.Add(10 * time.Minute)
	if out := run(); !strings.Contains(out, "no progress recorded") {
		t.Fatalf("second nudge missing: %q", out)
	}
}
