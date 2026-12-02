// Package hooks implements the Claude Code hook entrypoints.
//
// Every handler is fail-open: errors are logged to a file and the hook exits 0
// with no output, so the bus can never break or slow down a Claude session.
package hooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nseba/claude-bus/internal/api"
	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/client"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/store"
)

// Input is the subset of the Claude Code hook input we use.
type Input struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	Cwd            string `json:"cwd"`
	HookEventName  string `json:"hook_event_name"`
	Source         string `json:"source"`    // SessionStart: startup|resume|clear|compact|fork
	Reason         string `json:"reason"`    // SessionEnd
	ToolName       string `json:"tool_name"` // PostToolUse
	AgentID        string `json:"agent_id"`  // set inside subagents
}

// Output is the JSON a hook prints to add context.
type Output struct {
	HookSpecificOutput HookSpecificOutput `json:"hookSpecificOutput"`
}

// HookSpecificOutput carries additionalContext for SessionStart, UserPromptSubmit and PostToolUse.
type HookSpecificOutput struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

// MaxContext is kept well under Claude Code's 10,000-character cap.
const MaxContext = 8000

// Runner runs hooks; fields are injectable for tests.
type Runner struct {
	Client   *client.Client
	Now      func() time.Time
	StateDir string
	Log      io.Writer
	Host     string
}

// NewRunner builds a runner from the environment.
func NewRunner() *Runner {
	return &Runner{
		Client:   client.New(),
		Now:      time.Now,
		StateDir: filepath.Join(config.LogDir(), "state"),
		Host:     config.HostName(),
	}
}

// Run handles one hook event. It never returns an error to the caller: output
// is written to stdout only on success.
func (r *Runner) Run(event string, stdin io.Reader, stdout io.Writer) {
	defer func() {
		if p := recover(); p != nil {
			r.logf("%s: panic: %v", event, p)
		}
	}()
	var in Input
	if err := json.NewDecoder(io.LimitReader(stdin, 4<<20)).Decode(&in); err != nil {
		r.logf("%s: bad input: %v", event, err)
		return
	}
	if event == "" {
		event = in.HookEventName
	}
	if in.SessionID == "" {
		r.logf("%s: no session_id", event)
		return
	}
	if in.Cwd == "" {
		in.Cwd, _ = os.Getwd()
	}
	var text string
	var err error
	switch event {
	case "SessionStart":
		text, err = r.sessionStart(in)
	case "UserPromptSubmit":
		text, err = r.userPrompt(in)
	case "PostToolUse":
		text, err = r.postToolUse(in)
	case "Stop":
		err = r.heartbeat(in, 2*time.Second)
	case "SessionEnd":
		err = r.sessionEnd(in)
	default:
		r.logf("unknown event %q", event)
		return
	}
	if err != nil {
		r.logf("%s %s: %v", event, bus.ShortID(in.SessionID), err)
		return
	}
	if text == "" {
		return
	}
	if len(text) > MaxContext {
		text = text[:MaxContext-40] + "\n… (truncated; run `claude-bus read`)"
	}
	_ = json.NewEncoder(stdout).Encode(Output{HookSpecificOutput{HookEventName: event, AdditionalContext: text}})
}

func (r *Runner) logf(format string, a ...any) {
	w := r.Log
	if w == nil {
		dir := config.LogDir()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		p := filepath.Join(dir, "hooks.log")
		if fi, err := os.Stat(p); err == nil && fi.Size() > 1<<20 {
			_ = os.Rename(p, p+".1")
		}
		f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		defer f.Close()
		w = f
	}
	fmt.Fprintf(w, "%s %s\n", time.Now().Format(time.RFC3339), fmt.Sprintf(format, a...))
}

func (r *Runner) client(d time.Duration) *client.Client { return r.Client.WithTimeout(d) }

func (r *Runner) register(ctx context.Context, cl *client.Client, in Input) (store.Session, config.Repo, error) {
	repo, err := config.FindRepo(in.Cwd)
	if err != nil {
		r.logf("repo config: %v", err) // still register with defaults
		repo = config.Repo{Project: filepath.Base(in.Cwd)}
	}
	sess, err := cl.Register(ctx, bus.RegisterRequest{
		ID: in.SessionID, Label: config.SessionLabel(), Project: repo.Project, Groups: repo.Groups, Host: r.Host,
		Cwd: in.Cwd, GitBranch: config.GitBranch(in.Cwd), Channels: repo.Channels(),
	})
	return sess, repo, err
}

// ---------- SessionStart ----------

func (r *Runner) sessionStart(in Input) (string, error) {
	ctx := context.Background()
	cl := r.client(2 * time.Second)
	sess, repo, err := r.register(ctx, cl, in)
	if err != nil {
		return "", err
	}
	prefixes := []string{}
	if repo.Project != "" && repo.Path != "" {
		prefixes = append(prefixes, "proj:"+repo.Project+"/owner/", "proj:"+repo.Project+"/decision/")
	}
	d, err := cl.Digest(ctx, api.DigestRequest{Session: sess.ID, MaxMessages: 15, NotePrefixes: prefixes})
	if err != nil {
		return "", err
	}
	r.saveState(sess.ID, state{LastHeartbeat: r.Now(), LastAttention: r.Now()})
	return FormatDigest(d, r.Now()), nil
}

// FormatDigest renders the session-start digest (≤ ~60 lines).
func FormatDigest(d api.Digest, now time.Time) string {
	var b strings.Builder
	lines := 0
	w := func(format string, a ...any) {
		fmt.Fprintf(&b, format+"\n", a...)
		lines++
	}
	w("claude-bus: you are %s (session %s) on %s.", d.Self.Label, d.Self.ID, strings.Join(d.Self.Channels, ", "))
	w("When calling bus_* MCP tools pass session=%q. CLI calls pick it up from $CLAUDE_CODE_SESSION_ID.", d.Self.ID)

	if len(d.Peers) == 0 {
		w("Peers: none live.")
	} else {
		w("Peers (%d live):", len(d.Peers))
		for i, p := range d.Peers {
			if i == 10 {
				w("  … and %d more (claude-bus who)", len(d.Peers)-10)
				break
			}
			extra := []string{}
			if p.GitBranch != "" {
				extra = append(extra, p.GitBranch)
			}
			if p.Host != "" && p.Host != "host" {
				extra = append(extra, p.Host)
			}
			if p.StatusText != "" {
				extra = append(extra, oneLine(p.StatusText, 60))
			}
			tag := ""
			if len(extra) > 0 {
				tag = " [" + strings.Join(extra, ", ") + "]"
			}
			w("  - %s%s, %s", p.Label, tag, agoShort(now, p.LastSeenAt))
		}
	}

	for _, res := range d.Resources {
		if len(res.Holders) == 0 && len(res.Queue) == 0 && res.Name != "heavy" {
			continue
		}
		hs := []string{}
		for _, h := range res.Holders {
			s := h.Label
			if h.Note != "" {
				s += " (" + oneLine(h.Note, 50) + ")"
			}
			hs = append(hs, s)
		}
		line := fmt.Sprintf("Lease %s: %d/%d held", res.Name, len(res.Holders), res.Capacity)
		if len(hs) > 0 {
			line += " by " + strings.Join(hs, ", ")
		}
		if len(res.Queue) > 0 {
			line += fmt.Sprintf(", %d waiting", len(res.Queue))
		}
		w("%s", line)
		if lines > 20 {
			break
		}
	}

	if len(d.Notes) > 0 {
		w("Notes:")
		for i, n := range d.Notes {
			if i == 12 {
				w("  … %d more (claude-bus note list)", len(d.Notes)-12)
				break
			}
			w("  - %s v%d: %s", n.Key, n.Version, oneLine(n.Value, 100))
		}
	}

	if len(d.Messages) > 0 {
		if d.Unread > len(d.Messages) {
			w("Unread messages (last %d of %d, newest last):", len(d.Messages), d.Unread)
		} else {
			w("Unread messages (newest last):")
		}
		for _, m := range d.Messages {
			w("  %s", FormatMessage(m, 160))
		}
	}
	w("Conventions: wrap heavy commands as `claude-bus run --lease heavy -- <cmd>`; check/claim owner notes before large edits; use bus_wait instead of sleeping.")
	return strings.TrimRight(b.String(), "\n")
}

// FormatMessage renders one message on one line.
func FormatMessage(m store.Message, max int) string {
	from := m.From
	if from == "" {
		from = bus.ShortID(m.SessionID)
	}
	body := oneLine(m.Body, max)
	switch m.Kind {
	case "event":
		return fmt.Sprintf("[%s] * %s", m.Channel, body)
	case "request":
		return fmt.Sprintf("[%s] #%d REQUEST from %s: %s", m.Channel, m.Seq, from, body)
	case "reply":
		re := int64(0)
		if m.ReplyTo != nil {
			re = *m.ReplyTo
		}
		return fmt.Sprintf("[%s] #%d %s (reply to #%d): %s", m.Channel, m.Seq, from, re, body)
	default:
		return fmt.Sprintf("[%s] #%d %s: %s", m.Channel, m.Seq, from, body)
	}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

func agoShort(now, t time.Time) string {
	d := now.Sub(t)
	if d < time.Minute {
		return "active now"
	}
	return fmt.Sprintf("seen %dm ago", int(d.Minutes()))
}

// ---------- UserPromptSubmit / PostToolUse / Stop / SessionEnd ----------

// heartbeat refreshes presence, re-registering if the bus forgot the session
// (daemon restart, presence expiry while the laptop slept, …).
func (r *Runner) heartbeat(in Input, timeout time.Duration) error {
	ctx := context.Background()
	cl := r.client(timeout)
	err := cl.Heartbeat(ctx, in.SessionID, "")
	if client.IsNotFound(err) {
		_, _, err = r.register(ctx, cl, in)
	}
	return err
}

func (r *Runner) userPrompt(in Input) (string, error) {
	if err := r.heartbeat(in, time.Second); err != nil {
		return "", err
	}
	st := r.loadState(in.SessionID)
	st.LastHeartbeat = r.Now()
	defer r.saveState(in.SessionID, st)
	msgs, err := r.client(time.Second).Read(context.Background(), bus.ReadRequest{Session: in.SessionID, SkipLeaseEvents: true, SkipPresenceEvents: true, Limit: 50})
	if err != nil || len(msgs) == 0 {
		return "", err
	}
	return formatNew(msgs, 20), nil
}

func formatNew(msgs []store.Message, max int) string {
	var b strings.Builder
	n := len(msgs)
	if n > max {
		fmt.Fprintf(&b, "claude-bus: %d new messages (showing last %d; `claude-bus read --peek` for more):\n", n, max)
		msgs = msgs[n-max:]
	} else {
		fmt.Fprintf(&b, "claude-bus: %d new message(s):\n", n)
	}
	for _, m := range msgs {
		b.WriteString("  " + FormatMessage(m, 300) + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Throttles for PostToolUse, which fires on every tool call.
const (
	postCheckEvery     = 5 * time.Second  // don't hit the bus more often than this
	postHeartbeatEvery = 20 * time.Second // heartbeat cadence from tool calls
	postInjectEvery    = 60 * time.Second // max one non-direct injection per minute
)

func (r *Runner) postToolUse(in Input) (string, error) {
	now := r.Now()
	st := r.loadState(in.SessionID)
	if now.Sub(st.LastCheck) < postCheckEvery {
		return "", nil
	}
	st.LastCheck = now
	defer r.saveState(in.SessionID, st)
	if now.Sub(st.LastHeartbeat) >= postHeartbeatEvery {
		if err := r.heartbeat(in, 500*time.Millisecond); err != nil {
			return "", err
		}
		st.LastHeartbeat = now
	}
	ctx := context.Background()
	cl := r.client(500 * time.Millisecond)
	req := bus.ReadRequest{Session: in.SessionID, Attention: true, Peek: true, Limit: 20}
	msgs, err := cl.Read(ctx, req)
	if err != nil || len(msgs) == 0 {
		return "", err
	}
	direct := false
	for _, m := range msgs {
		if m.Kind != "request" {
			direct = true // addressed to this session by mention or meta.to
		}
	}
	if !direct && now.Sub(st.LastAttention) < postInjectEvery {
		return "", nil
	}
	req.Peek = false
	if msgs, err = cl.Read(ctx, req); err != nil || len(msgs) == 0 {
		return "", err
	}
	st.LastAttention = now
	return "claude-bus: needs your attention —\n" + strings.TrimPrefix(formatNew(msgs, 10), "claude-bus: "), nil
}

func (r *Runner) sessionEnd(in Input) error {
	err := r.client(time.Second).End(context.Background(), in.SessionID, "end:"+in.Reason)
	_ = os.Remove(r.statePath(in.SessionID))
	if client.IsNotFound(err) {
		return nil
	}
	return err
}

// ---------- per-session hook state ----------

type state struct {
	LastHeartbeat time.Time `json:"last_heartbeat"`
	LastCheck     time.Time `json:"last_check"`
	LastAttention time.Time `json:"last_attention"`
}

func (r *Runner) statePath(id string) string {
	safe := strings.Map(func(c rune) rune {
		if c == '/' || c == '\\' || c == ':' {
			return '_'
		}
		return c
	}, id)
	return filepath.Join(r.StateDir, safe+".json")
}

func (r *Runner) loadState(id string) state {
	var s state
	b, err := os.ReadFile(r.statePath(id))
	if err == nil {
		_ = json.Unmarshal(b, &s)
	}
	return s
}

func (r *Runner) saveState(id string, s state) {
	if err := os.MkdirAll(r.StateDir, 0o700); err != nil {
		return
	}
	b, _ := json.Marshal(s)
	p := r.statePath(id)
	tmp := p + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, p)
	}
}
