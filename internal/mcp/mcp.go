// Package mcp serves the bus as MCP tools over Streamable HTTP.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/store"
)

// Version is reported to MCP clients.
var Version = "dev"

// Headers clients may send to identify themselves.
const (
	HeaderSession = "X-Claude-Bus-Session"
	HeaderHost    = "X-Claude-Bus-Host"
)

// Handler returns the Streamable HTTP handler. It is stateless: every request
// is self-contained, so daemon restarts never break a client's MCP session.
//
// The SDK's localhost DNS-rebinding guard is disabled: containers reach the
// daemon as host.docker.internal, which some engines (OrbStack, Docker
// Desktop) deliver on the loopback interface, and the guard would reject
// that Host header. Rebinding protection is redundant here because every
// request needs the bearer token, and cross-origin browser requests are
// rejected by CrossOriginProtection.
func Handler(svc *bus.Service) http.Handler {
	srv := NewServer(svc)
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv },
		&sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: true, DisableLocalhostProtection: true})
	return http.NewCrossOriginProtection().Handler(h)
}

type tools struct{ svc *bus.Service }

// Common optional argument.
type sess struct {
	Session string `json:"session,omitempty" jsonschema:"your bus session id (given in the claude-bus SessionStart context)"`
}

type whoIn struct {
	Channel string `json:"channel,omitempty" jsonschema:"only sessions in this channel"`
}

type postIn struct {
	sess
	Channel string   `json:"channel" jsonschema:"global, proj:<name>, group:<name> or x:<name>"`
	Body    string   `json:"body"`
	Kind    string   `json:"kind,omitempty" jsonschema:"msg (default), request (asks others to act), reply"`
	ReplyTo int64    `json:"reply_to,omitempty" jsonschema:"seq of the message this answers"`
	To      []string `json:"to,omitempty" jsonschema:"session ids or labels this is addressed to"`
}

type readIn struct {
	sess
	Channels []string `json:"channels,omitempty" jsonschema:"default: your channels"`
	Peek     bool     `json:"peek,omitempty" jsonschema:"don't mark as read"`
}

type waitIn struct {
	sess
	Channels       []string `json:"channels,omitempty" jsonschema:"default: your channels"`
	TimeoutSeconds float64  `json:"timeout_seconds,omitempty" jsonschema:"default 60, max 600"`
}

type acquireIn struct {
	sess
	Resource    string  `json:"resource" jsonschema:"e.g. heavy, or a named lock like proj:x/lock/db-migrations"`
	TTLSeconds  float64 `json:"ttl_seconds,omitempty" jsonschema:"lease lifetime; default 60, max 14400. Released early on bus_lease_release or session end"`
	WaitSeconds float64 `json:"wait_seconds,omitempty" jsonschema:"max time to wait in the FIFO queue (max 600); 0 = fail if busy"`
	Note        string  `json:"note,omitempty"`
	Ticket      string  `json:"ticket,omitempty" jsonschema:"ticket from a previous queued result, keeps your queue position"`
}

type releaseIn struct {
	LeaseID string `json:"lease_id"`
}

type statusIn struct {
	Resource string `json:"resource,omitempty"`
}

type noteGetIn struct {
	Key string `json:"key" jsonschema:"<channel>/<path>, e.g. proj:x/owner/src/api"`
}

type noteSetIn struct {
	sess
	Key        string  `json:"key" jsonschema:"<channel>/<path>"`
	Value      string  `json:"value"`
	IfVersion  *int64  `json:"if_version,omitempty" jsonschema:"0 = create only; n = only if currently at version n"`
	TTLSeconds float64 `json:"ttl_seconds,omitempty" jsonschema:"note expires after this (soft claims)"`
}

type noteListIn struct {
	Prefix string `json:"prefix" jsonschema:"e.g. proj:x/owner/"`
}

type contListIn struct {
	Channel string `json:"channel,omitempty" jsonschema:"only continuities on this channel"`
	All     bool   `json:"all,omitempty" jsonschema:"include done and cancelled ones"`
}

type contShowIn struct {
	Continuity string `json:"continuity" jsonschema:"continuity id"`
}

type contCreateIn struct {
	sess
	ID      string         `json:"id,omitempty" jsonschema:"short lowercase id; derived from the title when omitted"`
	Title   string         `json:"title"`
	Goal    string         `json:"goal,omitempty" jsonschema:"what the whole run must achieve"`
	Channel string         `json:"channel,omitempty" jsonschema:"default: your project channel"`
	Items   []bus.ItemSpec `json:"items" jsonschema:"the plan: items with id, title, detail, deps (ids they wait for) and optional assignee (label, session id or proj:<name>)"`
}

type contAddIn struct {
	sess
	Continuity string         `json:"continuity"`
	Items      []bus.ItemSpec `json:"items"`
}

type contNextIn struct {
	sess
	Continuity  string  `json:"continuity"`
	Item        string  `json:"item,omitempty" jsonschema:"claim this item instead of the next in line"`
	WaitSeconds float64 `json:"wait_seconds,omitempty" jsonschema:"wait this long for an item to become ready (max 300)"`
}

type contProgressIn struct {
	sess
	Continuity string `json:"continuity"`
	Item       string `json:"item"`
	Text       string `json:"text" jsonschema:"what was done and what comes next"`
	Pct        int    `json:"pct,omitempty" jsonschema:"rough completion of the item, 1-100"`
}

type contFinishIn struct {
	sess
	Continuity string `json:"continuity"`
	Item       string `json:"item"`
	Outcome    string `json:"outcome" jsonschema:"done, failed, blocked (needs the user), released (back to the queue with a checkpoint) or skipped"`
	Text       string `json:"text,omitempty" jsonschema:"the result others can build on, the reason, or the checkpoint note"`
}

type contStatusIn struct {
	sess
	Continuity string `json:"continuity"`
	Status     string `json:"status" jsonschema:"paused, active (resume) or cancelled"`
	Note       string `json:"note,omitempty"`
}

// NewServer builds the MCP server with all bus tools.
func NewServer(svc *bus.Service) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "claude-bus", Version: Version}, &sdk.ServerOptions{
		Instructions: "Coordination bus shared by Claude Code sessions on this machine. Pass your session id (from the claude-bus SessionStart context) as `session`.",
	})
	t := &tools{svc: svc}
	ro := &sdk.ToolAnnotations{ReadOnlyHint: true}
	sdk.AddTool(s, &sdk.Tool{Name: "bus_who", Description: "List live Claude sessions (optionally in one channel).", Annotations: ro}, t.who)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_post", Description: "Post a message to a bus channel."}, t.post)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_read", Description: "Read unread messages on your channels (marks them read unless peek)."}, t.read)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_wait", Description: "Block until a new message arrives (instead of sleeping when waiting on another session)."}, t.wait)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_lease_acquire", Description: "Acquire a slot of a counting semaphore / named lock, FIFO. For shell commands prefer `claude-bus run --lease <res> -- <cmd>`."}, t.acquire)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_lease_release", Description: "Release a lease."}, t.release)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_lease_status", Description: "Show lease holders and queue.", Annotations: ro}, t.status)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_note_get", Description: "Get a shared note.", Annotations: ro}, t.noteGet)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_note_set", Description: "Set a shared note with optimistic concurrency (if_version)."}, t.noteSet)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_note_list", Description: "List shared notes under a key prefix.", Annotations: ro}, t.noteList)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_list", Description: "List continuities (shared, resumable work queues).", Annotations: ro}, t.contList)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_show", Description: "Show a continuity's queue: items by wave, owners, progress and members.", Annotations: ro}, t.contShow)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_create", Description: "Create a continuity from a plan and join it."}, t.contCreate)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_add", Description: "Add items to a continuity's queue (work discovered along the way)."}, t.contAdd)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_next", Description: "Claim the next ready item of a continuity, or get back the one you already hold."}, t.contNext)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_progress", Description: "Record progress on the continuity item you hold."}, t.contProgress)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_finish", Description: "Close your work on a continuity item: done, failed, blocked, released or skipped."}, t.contFinish)
	sdk.AddTool(s, &sdk.Tool{Name: "bus_continuity_set_status", Description: "Pause, resume or cancel a continuity."}, t.contStatus)
	return s
}

func text(s string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}}
}

// toolErr turns service errors into tool errors the model can read.
func toolErr(err error) (*sdk.CallToolResult, any, error) {
	r := text("error: " + err.Error())
	r.IsError = true
	return r, nil, nil
}

// resolveSession picks the caller's session: explicit arg, then the
// X-Claude-Bus-Session header, then the only live session on the caller's host.
func (t *tools) resolveSession(ctx context.Context, req *sdk.CallToolRequest, arg string) (string, error) {
	if arg != "" {
		return arg, nil
	}
	var h http.Header
	if req != nil && req.Extra != nil {
		h = req.Extra.Header
	}
	if v := h.Get(HeaderSession); v != "" {
		return v, nil
	}
	live, err := t.svc.Who(ctx, "")
	if err != nil {
		return "", err
	}
	host := h.Get(HeaderHost)
	var cands []store.Session
	for _, s := range live {
		if host == "" || s.Host == host {
			cands = append(cands, s)
		}
	}
	if len(cands) == 1 {
		return cands[0].ID, nil
	}
	return "", fmt.Errorf("%w: pass `session` (your session id is in the claude-bus SessionStart context, or run `echo $CLAUDE_CODE_SESSION_ID`); %d live sessions match", bus.ErrInvalid, len(cands))
}

func (t *tools) who(ctx context.Context, _ *sdk.CallToolRequest, in whoIn) (*sdk.CallToolResult, any, error) {
	ss, err := t.svc.Who(ctx, in.Channel)
	if err != nil {
		return toolErr(err)
	}
	if len(ss) == 0 {
		return text("no live sessions"), nil, nil
	}
	var b strings.Builder
	for _, s := range ss {
		fmt.Fprintf(&b, "%s (id %s) host=%s", s.Label, s.ID, s.Host)
		if s.GitBranch != "" {
			fmt.Fprintf(&b, " branch=%s", s.GitBranch)
		}
		if s.StatusText != "" {
			fmt.Fprintf(&b, " status=%q", s.StatusText)
		}
		fmt.Fprintf(&b, " channels=%s seen=%ds ago\n", strings.Join(s.Channels, ","), int(time.Since(s.LastSeenAt).Seconds()))
	}
	return text(strings.TrimRight(b.String(), "\n")), nil, nil
}

func (t *tools) post(ctx context.Context, req *sdk.CallToolRequest, in postIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	pr := bus.PostRequest{Channel: in.Channel, Session: id, Kind: in.Kind, Body: in.Body}
	if in.ReplyTo > 0 {
		pr.ReplyTo = &in.ReplyTo
		if pr.Kind == "" {
			pr.Kind = "reply"
		}
	}
	if len(in.To) > 0 {
		pr.Meta, _ = json.Marshal(map[string]any{"to": in.To})
	}
	m, err := t.svc.Post(ctx, pr)
	if err != nil {
		return toolErr(err)
	}
	return text(fmt.Sprintf("posted #%d to %s", m.Seq, m.Channel)), nil, nil
}

func formatMsgs(ms []store.Message) string {
	if len(ms) == 0 {
		return "no new messages"
	}
	var b strings.Builder
	for _, m := range ms {
		from := m.From
		switch m.Kind {
		case "event":
			fmt.Fprintf(&b, "[%s] * %s\n", m.Channel, m.Body)
		case "request":
			fmt.Fprintf(&b, "[%s] #%d REQUEST from %s: %s\n", m.Channel, m.Seq, from, m.Body)
		case "reply":
			fmt.Fprintf(&b, "[%s] #%d %s (reply to #%d): %s\n", m.Channel, m.Seq, from, deref(m.ReplyTo), m.Body)
		default:
			fmt.Fprintf(&b, "[%s] #%d %s: %s\n", m.Channel, m.Seq, from, m.Body)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func (t *tools) read(ctx context.Context, req *sdk.CallToolRequest, in readIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	ms, err := t.svc.Read(ctx, bus.ReadRequest{Session: id, Channels: in.Channels, Peek: in.Peek})
	if err != nil {
		return toolErr(err)
	}
	return text(formatMsgs(ms)), nil, nil
}

func (t *tools) wait(ctx context.Context, req *sdk.CallToolRequest, in waitIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	to := in.TimeoutSeconds
	if to <= 0 {
		to = 60
	}
	if to > 600 {
		to = 600
	}
	ms, err := t.svc.Wait(ctx, bus.ReadRequest{Session: id, Channels: in.Channels, SkipLeaseEvents: true, SkipPresenceEvents: true, SkipContinuityProgress: true}, time.Duration(to*float64(time.Second)))
	if err != nil {
		return toolErr(err)
	}
	if len(ms) == 0 {
		return text(fmt.Sprintf("timed out after %gs with no new messages", to)), nil, nil
	}
	return text(formatMsgs(ms)), nil, nil
}

func (t *tools) acquire(ctx context.Context, req *sdk.CallToolRequest, in acquireIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	if in.TTLSeconds > 14400 {
		in.TTLSeconds = 14400
	}
	r, err := t.svc.Acquire(ctx, bus.AcquireRequest{Resource: in.Resource, Session: id, TTLSeconds: in.TTLSeconds,
		WaitSeconds: in.WaitSeconds, Note: in.Note, Ticket: in.Ticket})
	if err != nil {
		return toolErr(err)
	}
	switch r.Status {
	case "granted":
		return text(fmt.Sprintf("granted: lease_id=%s resource=%s expires=%s (release with bus_lease_release)",
			r.Lease.ID, r.Lease.Resource, r.Lease.ExpiresAt.Local().Format("15:04:05"))), nil, nil
	case "queued":
		return text(fmt.Sprintf("queued at position %d; call again with ticket=%s within 15s to keep your place. Held by: %s",
			r.Position, r.Ticket, holders(r.Holders))), nil, nil
	default:
		return text("busy, held by: " + holders(r.Holders)), nil, nil
	}
}

func holders(hs []bus.HolderInfo) string {
	if len(hs) == 0 {
		return "nobody"
	}
	var out []string
	for _, h := range hs {
		s := h.Label
		if h.Note != "" {
			s += " (" + h.Note + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func (t *tools) release(ctx context.Context, _ *sdk.CallToolRequest, in releaseIn) (*sdk.CallToolResult, any, error) {
	if err := t.svc.Release(ctx, in.LeaseID); err != nil {
		return toolErr(err)
	}
	return text("released"), nil, nil
}

func (t *tools) status(ctx context.Context, _ *sdk.CallToolRequest, in statusIn) (*sdk.CallToolResult, any, error) {
	rs, err := t.svc.Status(ctx, in.Resource)
	if err != nil {
		return toolErr(err)
	}
	var b strings.Builder
	for _, r := range rs {
		fmt.Fprintf(&b, "%s: %d/%d held", r.Name, len(r.Holders), r.Capacity)
		if len(r.Holders) > 0 {
			fmt.Fprintf(&b, " by %s", holders(r.Holders))
		}
		if len(r.Queue) > 0 {
			fmt.Fprintf(&b, "; queue: %s", holders(r.Queue))
		}
		b.WriteString("\n")
	}
	if b.Len() == 0 {
		return text("no resources in use"), nil, nil
	}
	return text(strings.TrimRight(b.String(), "\n")), nil, nil
}

func formatNote(n store.Note) string {
	s := fmt.Sprintf("%s v%d by %s at %s", n.Key, n.Version, n.UpdatedBy, n.UpdatedAt.Local().Format("2006-01-02 15:04"))
	if n.ExpiresAt != nil {
		s += ", expires " + n.ExpiresAt.Local().Format("15:04")
	}
	return s + "\n" + n.Value
}

func (t *tools) noteGet(ctx context.Context, _ *sdk.CallToolRequest, in noteGetIn) (*sdk.CallToolResult, any, error) {
	n, err := t.svc.NoteGet(ctx, in.Key)
	if errors.Is(err, bus.ErrNotFound) {
		return text("no such note (version 0; create with if_version=0)"), nil, nil
	}
	if err != nil {
		return toolErr(err)
	}
	return text(formatNote(n)), nil, nil
}

func (t *tools) noteSet(ctx context.Context, req *sdk.CallToolRequest, in noteSetIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	n, err := t.svc.NoteSet(ctx, bus.NoteSetRequest{Key: in.Key, Value: in.Value, Session: id, IfVersion: in.IfVersion, TTLSeconds: in.TTLSeconds})
	if err != nil {
		return toolErr(err)
	}
	return text(fmt.Sprintf("%s now at v%d", n.Key, n.Version)), nil, nil
}

func (t *tools) noteList(ctx context.Context, _ *sdk.CallToolRequest, in noteListIn) (*sdk.CallToolResult, any, error) {
	ns, err := t.svc.NoteList(ctx, in.Prefix, 100)
	if err != nil {
		return toolErr(err)
	}
	if len(ns) == 0 {
		return text("no notes under " + in.Prefix), nil, nil
	}
	var b strings.Builder
	for _, n := range ns {
		v := strings.Join(strings.Fields(n.Value), " ")
		if len(v) > 200 {
			v = v[:200] + "…"
		}
		fmt.Fprintf(&b, "%s v%d (%s): %s\n", n.Key, n.Version, bus.ShortID(n.UpdatedBy), v)
	}
	return text(strings.TrimRight(b.String(), "\n")), nil, nil
}

// ---------- continuity ----------

func itemGlyph(it store.ContinuityItem) string {
	switch it.Status {
	case store.ItemDone:
		return "done"
	case store.ItemInProgress:
		return "in progress"
	case store.ItemPending:
		if it.Ready {
			return "ready"
		}
		return "waiting"
	}
	return it.Status
}

func formatContinuity(v bus.ContinuityView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s [%s] on %s: %s\n%s\n", v.ID, v.Status, v.Channel, v.Title, v.Counts)
	if v.Goal != "" {
		fmt.Fprintf(&b, "goal: %s\n", v.Goal)
	}
	for _, it := range v.Items {
		fmt.Fprintf(&b, "- %s (wave %d, %s) %s", it.ID, it.Wave+1, itemGlyph(it), it.Title)
		if len(it.Deps) > 0 {
			fmt.Fprintf(&b, " | after %s", strings.Join(it.Deps, ","))
		}
		if it.Assignee != "" {
			fmt.Fprintf(&b, " | for %s", it.Assignee)
		}
		if it.OwnerLabel != "" {
			fmt.Fprintf(&b, " | %s", it.OwnerLabel)
		}
		if it.Status == store.ItemInProgress || it.Status == store.ItemPending {
			if it.Progress != "" {
				fmt.Fprintf(&b, " | progress: %s", oneLine(it.Progress, 160))
			}
		} else if it.Result != "" {
			fmt.Fprintf(&b, " | result: %s", oneLine(it.Result, 160))
		}
		b.WriteString("\n")
	}
	var ms []string
	for _, m := range v.Members {
		if m.LeftAt == nil {
			state := "live"
			if !m.Live {
				state = "away"
			}
			ms = append(ms, m.Label+" ("+state+")")
		}
	}
	if len(ms) > 0 {
		fmt.Fprintf(&b, "members: %s", strings.Join(ms, ", "))
	}
	return strings.TrimRight(b.String(), "\n")
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max-1]) + "…"
	}
	return s
}

func (t *tools) contList(ctx context.Context, _ *sdk.CallToolRequest, in contListIn) (*sdk.CallToolResult, any, error) {
	vs, err := t.svc.ContinuityList(ctx, in.Channel, in.All)
	if err != nil {
		return toolErr(err)
	}
	if len(vs) == 0 {
		return text("no continuities"), nil, nil
	}
	var b strings.Builder
	for _, v := range vs {
		fmt.Fprintf(&b, "%s [%s] on %s: %s — %s\n", v.ID, v.Status, v.Channel, v.Title, v.Counts)
	}
	return text(strings.TrimRight(b.String(), "\n")), nil, nil
}

func (t *tools) contShow(ctx context.Context, _ *sdk.CallToolRequest, in contShowIn) (*sdk.CallToolResult, any, error) {
	v, err := t.svc.ContinuityGet(ctx, in.Continuity, 0)
	if err != nil {
		return toolErr(err)
	}
	return text(formatContinuity(v)), nil, nil
}

func (t *tools) contCreate(ctx context.Context, req *sdk.CallToolRequest, in contCreateIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	v, err := t.svc.ContinuityCreate(ctx, bus.ContinuityCreateRequest{ID: in.ID, Channel: in.Channel, Title: in.Title, Goal: in.Goal, Session: id, Items: in.Items})
	if err != nil {
		return toolErr(err)
	}
	return text("created\n" + formatContinuity(v)), nil, nil
}

func (t *tools) contAdd(ctx context.Context, req *sdk.CallToolRequest, in contAddIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	items, err := t.svc.ContinuityAdd(ctx, in.Continuity, id, in.Items)
	if err != nil {
		return toolErr(err)
	}
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "added %s %q (%s)\n", it.ID, it.Title, itemGlyph(it))
	}
	return text(strings.TrimRight(b.String(), "\n")), nil, nil
}

func (t *tools) contNext(ctx context.Context, req *sdk.CallToolRequest, in contNextIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	if in.WaitSeconds > 300 {
		in.WaitSeconds = 300
	}
	r, err := t.svc.ContinuityNext(ctx, in.Continuity, bus.NextRequest{Session: id, Item: in.Item, WaitSeconds: in.WaitSeconds})
	if err != nil {
		return toolErr(err)
	}
	var b strings.Builder
	if r.Item == nil {
		fmt.Fprintf(&b, "%s: %s\n%s", r.Status, r.Counts, r.Hint)
		for _, o := range r.Others {
			fmt.Fprintf(&b, "\nin progress: %s %q by %s", o.ID, o.Title, o.OwnerLabel)
		}
		return text(b.String()), nil, nil
	}
	fmt.Fprintf(&b, "%s: item %s %q of continuity %s (%s)\n", r.Status, r.Item.ID, r.Item.Title, r.ID, r.Counts)
	if r.Goal != "" {
		fmt.Fprintf(&b, "goal of the run: %s\n", r.Goal)
	}
	if r.Item.Detail != "" {
		fmt.Fprintf(&b, "detail: %s\n", r.Item.Detail)
	}
	for _, d := range r.Inputs {
		fmt.Fprintf(&b, "depends on %s %q (%s by %s): %s\n", d.ID, d.Title, d.Status, d.By, d.Result)
	}
	if r.Item.Progress != "" {
		fmt.Fprintf(&b, "last recorded progress: %s\n", r.Item.Progress)
	}
	for _, l := range r.Log {
		fmt.Fprintf(&b, "history %s %s %s: %s\n", l.At.Local().Format("01-02 15:04"), l.Label, l.Kind, oneLine(l.Text, 300))
	}
	b.WriteString("Report with bus_continuity_progress; close with bus_continuity_finish.")
	return text(b.String()), nil, nil
}

func (t *tools) contProgress(ctx context.Context, req *sdk.CallToolRequest, in contProgressIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	it, err := t.svc.ContinuityProgress(ctx, in.Continuity, in.Item, id, in.Text, in.Pct)
	if err != nil {
		return toolErr(err)
	}
	return text("progress recorded on " + it.ID), nil, nil
}

func (t *tools) contFinish(ctx context.Context, req *sdk.CallToolRequest, in contFinishIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	it, counts, err := t.svc.ContinuityFinish(ctx, in.Continuity, in.Item, id, in.Outcome, in.Text)
	if err != nil {
		return toolErr(err)
	}
	return text(fmt.Sprintf("%s is %s — %s", it.ID, it.Status, counts)), nil, nil
}

func (t *tools) contStatus(ctx context.Context, req *sdk.CallToolRequest, in contStatusIn) (*sdk.CallToolResult, any, error) {
	id, err := t.resolveSession(ctx, req, in.Session)
	if err != nil {
		return toolErr(err)
	}
	v, err := t.svc.ContinuitySetStatus(ctx, in.Continuity, id, in.Status, in.Note)
	if err != nil {
		return toolErr(err)
	}
	return text(fmt.Sprintf("%s is %s — %s", v.ID, v.Status, v.Counts)), nil, nil
}
