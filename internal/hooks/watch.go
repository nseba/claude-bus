package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/store"
)

// The watcher is the session's bus listener. Claude Code runs it as an
// asyncRewake hook on SessionStart (startup, resume, clear, compact),
// UserPromptSubmit and Stop. It blocks until a message arrives that should
// wake the session, then prints it to stderr and exits 2: Claude Code shows
// the text to the model as a system reminder and wakes it, even when the
// session is idle. The turn that follows ends with a Stop hook, which starts
// the next watcher.
//
// The model never starts or restarts a listener, so nothing is lost when it
// forgets: on compaction, after /clear, or during a long busy turn.
//
// Every hook start writes a new token to the session's watch file. An older
// watcher that sees a token that isn't its own exits quietly, so a session
// has one live watcher, the newest.

// WatchTimeout is the hook timeout written into hook configs, in seconds.
// The watcher stops a few minutes before it on its own.
const WatchTimeout = 86400

const (
	watchChunk  = 25 * time.Second // longest single long-poll; bounds how long a superseded watcher lingers
	watchMargin = 5 * time.Minute  // stop this long before the hook timeout
)

// Wake modes, from CLAUDE_BUS_WAKE.
const (
	WakeAttention = "attention" // requests and messages addressed to the session (default)
	WakeAll       = "all"       // every message on the session's channels
	WakeOff       = "off"       // no watcher
)

// WakeMode reads CLAUDE_BUS_WAKE.
func WakeMode() string {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("CLAUDE_BUS_WAKE"))); v {
	case WakeAll, WakeOff:
		return v
	case "0", "false", "no", "none":
		return WakeOff
	default:
		return WakeAttention
	}
}

type watchFile struct {
	Token   string    `json:"token"`
	PID     int       `json:"pid"`
	Event   string    `json:"event,omitempty"`
	Started time.Time `json:"started"`
}

func (r *Runner) watchPath(id string) string {
	return strings.TrimSuffix(r.statePath(id), ".json") + ".watch"
}

func (r *Runner) currentWatcher(id string) string {
	b, err := os.ReadFile(r.watchPath(id))
	if err != nil {
		return ""
	}
	var w watchFile
	_ = json.Unmarshal(b, &w)
	return w.Token
}

func (r *Runner) claimWatcher(id string, w watchFile) error {
	if err := os.MkdirAll(r.StateDir, 0o700); err != nil {
		return err
	}
	b, _ := json.Marshal(w)
	p := r.watchPath(id)
	tmp := fmt.Sprintf("%s.%d.tmp", p, os.Getpid())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Watch runs the watcher hook and returns its exit code: 2 to wake the
// session with what it wrote to stderr, 0 otherwise. Like every hook it is
// fail-open: an error means exit 0 and a line in hooks.log.
func (r *Runner) Watch(stdin io.Reader, stderr io.Writer) (code int) {
	defer func() {
		if p := recover(); p != nil {
			r.logf("Watch: panic: %v", p)
			code = 0
		}
	}()
	var in Input
	if err := json.NewDecoder(io.LimitReader(stdin, 4<<20)).Decode(&in); err != nil {
		r.logf("Watch: bad input: %v", err)
		return 0
	}
	mode := WakeMode()
	if in.SessionID == "" || in.AgentID != "" || mode == WakeOff {
		return 0
	}
	max := r.WatchMax
	if d, err := time.ParseDuration(os.Getenv("CLAUDE_BUS_WATCH_MAX")); max <= 0 && err == nil && d > 0 {
		max = d
	}
	if max <= 0 || max > WatchTimeout*time.Second-watchMargin {
		max = WatchTimeout*time.Second - watchMargin
	}
	if r.WatchChunk <= 0 {
		if d, err := time.ParseDuration(os.Getenv("CLAUDE_BUS_WATCH_POLL")); err == nil && d > 0 {
			r.WatchChunk = d
		}
	}
	return r.watch(context.Background(), in, mode, max, stderr)
}

func (r *Runner) watch(ctx context.Context, in Input, mode string, max time.Duration, stderr io.Writer) int {
	start := r.Now()
	token := fmt.Sprintf("%d-%d", os.Getpid(), start.UnixNano())
	if err := r.claimWatcher(in.SessionID, watchFile{Token: token, PID: os.Getpid(), Event: in.HookEventName, Started: start}); err != nil {
		r.logf("Watch %s: %v", bus.ShortID(in.SessionID), err)
		return 0
	}
	req := bus.ReadRequest{Session: in.SessionID, Peek: true, Limit: 20,
		SkipLeaseEvents: true, SkipPresenceEvents: true, SkipContinuityProgress: true}
	if mode == WakeAttention {
		req.Attention = true
	}
	chunk := r.WatchChunk
	if chunk <= 0 {
		chunk = watchChunk
	}
	backoff := time.Second
	parent := os.Getppid()
	for {
		if r.currentWatcher(in.SessionID) != token {
			return 0 // a newer watcher took over, or the session ended
		}
		if os.Getppid() != parent {
			return 0 // orphaned: Claude Code exited without a SessionEnd hook
		}
		left := max - r.Now().Sub(start)
		if left <= 0 {
			// Wake once so the turn's Stop hook starts a fresh watcher;
			// exiting quietly would leave an idle session deaf.
			_, _ = fmt.Fprintf(stderr, "claude-bus: no bus messages for you in the last %s. This only restarts the bus listener: there is nothing to do, so end your turn without a reply.", max.Round(time.Minute))
			return 2
		}
		d := min(chunk, left)
		msgs, err := r.client(d+15*time.Second).Wait(ctx, req, d)
		switch {
		case client.IsNotFound(err):
			return 0 // session ended
		case err != nil:
			if !client.IsUnavailable(err) {
				r.logf("Watch %s: %v", bus.ShortID(in.SessionID), err)
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		if len(msgs) == 0 || r.currentWatcher(in.SessionID) != token {
			continue // the loop head decides whether to keep going
		}
		// Consume them now that this watcher will deliver them. Another hook
		// (PostToolUse) may have delivered them in between; then keep waiting.
		read := req
		read.Peek = false
		if msgs, err = r.client(5*time.Second).Read(ctx, read); err != nil || len(msgs) == 0 {
			continue
		}
		_, _ = fmt.Fprint(stderr, wakeText(msgs, mode))
		return 2
	}
}

func wakeText(msgs []store.Message, mode string) string {
	head := "claude-bus: a bus message for you arrived"
	if len(msgs) > 1 {
		head = fmt.Sprintf("claude-bus: %d bus messages for you arrived", len(msgs))
	}
	if mode == WakeAll {
		head = strings.Replace(head, "for you", "on your channels", 1)
	}
	var b strings.Builder
	b.WriteString(head + ". Act on them or reply (bus_post or `claude-bus post`); if nothing is needed, end your turn without a reply. The bus listener restarts by itself, don't start one.\n")
	for _, m := range msgs {
		b.WriteString("  " + FormatMessage(m, 1500) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
