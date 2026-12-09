// Package bus is the service layer shared by the REST API and the MCP server.
package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/store"
)

// Errors returned by the service. The API layer maps them to HTTP codes.
var (
	ErrNotFound = errors.New("not found")
	ErrInvalid  = errors.New("invalid request")
	ErrConflict = errors.New("conflict")
)

// SystemSession is the author of auto-posted events.
const SystemSession = "bus"

// Service implements sessions, channels, leases and notes.
type Service struct {
	st  *store.Store
	log *slog.Logger
	now func() time.Time

	cfgMu sync.RWMutex
	cfg   config.Daemon

	mu        sync.Mutex
	resources map[string]*resState // by resource name
	tickets   map[string]*waiter   // by ticket id
	notifyCh  chan struct{}        // closed and replaced on every new message

	stopOnce sync.Once
	stop     chan struct{}
	wg       sync.WaitGroup
}

type resState struct {
	leases map[string]*store.Lease
	queue  []*waiter
}

type waiter struct {
	ticket   string
	resource string
	session  string
	note     string
	ttl      time.Duration
	enqueued time.Time
	lastPoll time.Time
	polling  int
	lease    *store.Lease // set when granted
	done     chan struct{}
}

// New creates the service and loads persisted leases.
func New(st *store.Store, cfg config.Daemon, log *slog.Logger) (*Service, error) {
	if log == nil {
		log = slog.Default()
	}
	s := &Service{
		st: st, log: log, now: func() time.Time { return time.Now().UTC() }, cfg: cfg,
		resources: map[string]*resState{}, tickets: map[string]*waiter{},
		notifyCh: make(chan struct{}), stop: make(chan struct{}),
	}
	ls, err := st.AllLeases(context.Background())
	if err != nil {
		return nil, err
	}
	for i := range ls {
		l := ls[i]
		s.res(l.Resource).leases[l.ID] = &l
	}
	return s, nil
}

// SetClock replaces the clock (tests).
func (s *Service) SetClock(f func() time.Time) { s.now = f }

// Config returns the current daemon config.
func (s *Service) Config() config.Daemon {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg
}

// SetConfig swaps the config (SIGHUP reload). Capacity increases take effect immediately.
func (s *Service) SetConfig(c config.Daemon) {
	s.cfgMu.Lock()
	s.cfg = c
	s.cfgMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.resources {
		s.grantLocked(context.Background(), name)
	}
}

func (s *Service) res(name string) *resState {
	r := s.resources[name]
	if r == nil {
		r = &resState{leases: map[string]*store.Lease{}}
		s.resources[name] = r
	}
	return r
}

func newID() string { return ulid.Make().String() }

// ---------- validation ----------

var chanRe = regexp.MustCompile(`^(global|(proj|group|x):[A-Za-z0-9][A-Za-z0-9._\-/]{0,127})$`)

// ValidChannel reports whether name is a valid channel name.
func ValidChannel(name string) bool {
	return chanRe.MatchString(name) && !strings.Contains(name, "//")
}

// channelOf returns the owning channel of a key "<channel>/<path>", or "".
func channelOf(key string) string {
	// Channel names may not contain "/" in the first segment after the prefix,
	// so the channel is everything before the first "/".
	i := strings.Index(key, "/")
	if i <= 0 {
		return ""
	}
	c := key[:i]
	if !ValidChannel(c) {
		return ""
	}
	return c
}

// resourceChannel is the channel lease events for a resource go to.
func resourceChannel(resource string) string {
	if c := channelOf(resource); c != "" {
		return c
	}
	return "global"
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

// ---------- notification ----------

func (s *Service) notifyLocked() {
	close(s.notifyCh)
	s.notifyCh = make(chan struct{})
}

func (s *Service) waitCh() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notifyCh
}

func (s *Service) eventLocked(ctx context.Context, channel, body string, meta map[string]any) {
	b, _ := json.Marshal(meta)
	_, err := s.st.InsertMessage(ctx, store.Message{
		Channel: channel, SessionID: SystemSession, Kind: "event", Body: body, Meta: b, CreatedAt: s.now(),
	})
	if err != nil {
		s.log.Warn("post event", "err", err)
		return
	}
	s.notifyLocked()
}

// who returns a short display name for a session id.
func (s *Service) who(ctx context.Context, id string) string {
	if sess, err := s.st.GetSession(ctx, id); err == nil && sess.Label != "" {
		return sess.Label
	}
	return ShortID(id)
}

// ShortID shortens long ids for display.
func ShortID(id string) string {
	if len(id) > 8 && !strings.Contains(id, ":") {
		return id[:8]
	}
	return id
}

// ---------- sessions ----------

// RegisterRequest registers or refreshes a session.
type RegisterRequest struct {
	ID         string   `json:"id"`
	Label      string   `json:"label,omitempty"`
	Project    string   `json:"project,omitempty"`
	Groups     []string `json:"groups,omitempty"`
	Host       string   `json:"host,omitempty"`
	Cwd        string   `json:"cwd,omitempty"`
	GitBranch  string   `json:"git_branch,omitempty"`
	StatusText string   `json:"status_text,omitempty"`
	Channels   []string `json:"channels,omitempty"`
}

// Register creates or revives a session and sets its channels. It posts a
// "joined" event to each channel when the session was not live before.
func (s *Service) Register(ctx context.Context, r RegisterRequest) (store.Session, error) {
	if r.ID == "" {
		r.ID = newID()
	}
	if len(r.Channels) == 0 {
		r.Channels = []string{"global"}
	}
	for _, c := range r.Channels {
		if !ValidChannel(c) {
			return store.Session{}, invalid("bad channel %q", c)
		}
	}
	if r.Label == "" {
		r.Label = defaultLabel(r)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	prev, err := s.st.GetSession(ctx, r.ID)
	wasLive := err == nil && prev.EndedAt == nil && now.Sub(prev.LastSeenAt) <= s.Config().PresenceTTL.Duration
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Session{}, err
	}
	if err := s.st.UpsertSession(ctx, store.Session{
		ID: r.ID, Label: r.Label, Project: r.Project, Groups: r.Groups, Host: r.Host,
		Cwd: r.Cwd, GitBranch: r.GitBranch, StatusText: r.StatusText,
	}, now); err != nil {
		return store.Session{}, err
	}
	// Keep the channels of continuities the session works on, so a
	// re-registration (resume, daemon restart) doesn't cut it off from them.
	if ms, err := s.st.Memberships(ctx, r.ID); err == nil {
		have := map[string]bool{}
		for _, c := range r.Channels {
			have[c] = true
		}
		for _, m := range ms {
			if c, err := s.st.GetContinuity(ctx, m.Continuity); err == nil && !have[c.Channel] &&
				(c.Status == store.ContinuityActive || c.Status == store.ContinuityPaused) {
				have[c.Channel] = true
				r.Channels = append(r.Channels, c.Channel)
			}
		}
	}
	if err := s.st.SetSessionChannels(ctx, r.ID, r.Channels, now); err != nil {
		return store.Session{}, err
	}
	sess, err := s.st.GetSession(ctx, r.ID)
	if err != nil {
		return sess, err
	}
	newCh := map[string]bool{}
	for _, c := range r.Channels {
		newCh[c] = true
	}
	if wasLive {
		for _, c := range prev.Channels {
			delete(newCh, c) // only announce on channels it newly joined
		}
	}
	desc := sess.Label
	if r.GitBranch != "" {
		desc += " (" + r.GitBranch + ")"
	}
	for _, c := range r.Channels {
		if newCh[c] {
			s.eventLocked(ctx, c, desc+" joined", map[string]any{"event": "session.joined", "session": r.ID})
		}
	}
	return sess, nil
}

func defaultLabel(r RegisterRequest) string {
	p := r.Project
	if p == "" {
		p = "session"
	}
	l := p + "#" + strings.ToLower(ShortID(r.ID))
	if len(l) > 6 && len(r.ID) >= 4 {
		l = p + "#" + strings.ToLower(r.ID[:4])
	}
	if r.Host != "" && r.Host != "host" {
		h := r.Host
		if i := strings.LastIndex(h, ":"); i >= 0 {
			h = h[i+1:] // "devc:api" → "api", "container:3f2a…" → "3f2a…"
		}
		if len(h) > 12 {
			h = h[:12]
		}
		l += "@" + h
	}
	return l
}

// Heartbeat refreshes presence. A session that only expired (it was silent
// for longer than the presence TTL, for example while the machine slept)
// becomes live again with its label and channels. Returns ErrNotFound if the
// session is unknown or ended explicitly, so the caller can re-register.
func (s *Service) Heartbeat(ctx context.Context, id, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ok, err := s.st.Touch(ctx, id, status, s.now())
	if err != nil || ok {
		return err
	}
	if ok, err = s.st.Revive(ctx, id, s.now()); err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	if sess, err := s.st.GetSession(ctx, id); err == nil {
		for _, c := range sess.Channels {
			s.eventLocked(ctx, c, sess.Label+" is back", map[string]any{"event": "session.joined", "session": id})
		}
	}
	return nil
}

// End marks a session ended and releases everything it holds.
func (s *Service) End(ctx context.Context, id, reason string) error {
	if reason == "" {
		reason = "ended"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endLocked(ctx, id, reason)
}

func (s *Service) endLocked(ctx context.Context, id, reason string) error {
	sess, err := s.st.GetSession(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	ok, err := s.st.EndSession(ctx, id, reason, s.now())
	if err != nil {
		return err
	}
	s.releaseSessionLocked(ctx, id, reason)
	if !ok {
		return nil
	}
	verb := "left"
	ev := "session.left"
	if reason == "expired" {
		verb, ev = "expired", "session.expired"
	}
	for _, c := range sess.Channels {
		s.eventLocked(ctx, c, sess.Label+" "+verb, map[string]any{"event": ev, "session": id})
	}
	return nil
}

// Session returns one session.
func (s *Service) Session(ctx context.Context, id string) (store.Session, error) {
	sess, err := s.st.GetSession(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return sess, ErrNotFound
	}
	return sess, err
}

// Who lists live sessions, optionally only those in channel.
func (s *Service) Who(ctx context.Context, channel string) ([]store.Session, error) {
	if channel != "" && !ValidChannel(channel) {
		return nil, invalid("bad channel %q", channel)
	}
	out, err := s.st.LiveSessions(ctx, s.now().Add(-s.Config().PresenceTTL.Duration), channel)
	if out == nil {
		out = []store.Session{}
	}
	return out, err
}

// Join adds a channel to a session.
func (s *Service) Join(ctx context.Context, id, channel string) error {
	if !ValidChannel(channel) {
		return invalid("bad channel %q", channel)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.st.GetSession(ctx, id); err != nil {
		return ErrNotFound
	}
	return s.st.AddSessionChannel(ctx, id, channel, s.now())
}

// ---------- messages ----------

// PostRequest posts a message.
type PostRequest struct {
	Channel string          `json:"channel"`
	Session string          `json:"session"`
	Kind    string          `json:"kind,omitempty"`
	Body    string          `json:"body"`
	Meta    json.RawMessage `json:"meta,omitempty"`
	ReplyTo *int64          `json:"reply_to,omitempty"`
}

// Post appends a message to a channel (creating it implicitly).
func (s *Service) Post(ctx context.Context, r PostRequest) (store.Message, error) {
	if !ValidChannel(r.Channel) {
		return store.Message{}, invalid("bad channel %q (use global, proj:<name>, group:<name> or x:<name>)", r.Channel)
	}
	if r.Kind == "" {
		r.Kind = "msg"
	}
	switch r.Kind {
	case "msg", "event", "request", "reply":
	default:
		return store.Message{}, invalid("bad kind %q", r.Kind)
	}
	if strings.TrimSpace(r.Body) == "" {
		return store.Message{}, invalid("empty body")
	}
	if len(r.Body) > 16*1024 {
		return store.Message{}, invalid("body too long (max 16KiB)")
	}
	if r.Session == "" {
		return store.Message{}, invalid("session required")
	}
	if len(r.Meta) > 0 && !json.Valid(r.Meta) {
		return store.Message{}, invalid("meta must be JSON")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.st.InsertMessage(ctx, store.Message{
		Channel: r.Channel, SessionID: r.Session, Kind: r.Kind, Body: r.Body, Meta: r.Meta, ReplyTo: r.ReplyTo, CreatedAt: s.now(),
	})
	if err != nil {
		return m, err
	}
	_, _ = s.st.Touch(ctx, r.Session, "", s.now())
	s.notifyLocked()
	return m, nil
}

// ReadRequest reads unread messages.
type ReadRequest struct {
	Session  string   `json:"session"`
	Channels []string `json:"channels,omitempty"`
	Peek     bool     `json:"peek,omitempty"`
	Limit    int      `json:"limit,omitempty"`
	// IncludeOwn returns the reader's own messages too (they are skipped by default).
	IncludeOwn bool `json:"include_own,omitempty"`
	// Attention returns only requests and messages addressed to the reader,
	// using a separate cursor so the normal cursor is unaffected.
	Attention bool `json:"attention,omitempty"`
	// SkipLeaseEvents drops lease.* events from the result (cursor still advances).
	SkipLeaseEvents bool `json:"skip_lease_events,omitempty"`
	// SkipPresenceEvents drops session joined/left/expired events (cursor still advances).
	SkipPresenceEvents bool `json:"skip_presence_events,omitempty"`
	// SkipContinuityProgress drops continuity progress, claim and membership
	// chatter, keeping results, failures, plan changes and anything addressed
	// to the reader (cursor still advances).
	SkipContinuityProgress bool `json:"skip_continuity_progress,omitempty"`
}

const attnSuffix = "#attn"

func (s *Service) channelsFor(ctx context.Context, r ReadRequest) ([]string, error) {
	if len(r.Channels) > 0 {
		for _, c := range r.Channels {
			if !ValidChannel(c) {
				return nil, invalid("bad channel %q", c)
			}
		}
		return r.Channels, nil
	}
	chs, err := s.st.SessionChannels(ctx, r.Session)
	if err != nil {
		return nil, err
	}
	if len(chs) == 0 {
		chs = []string{"global"}
	}
	return chs, nil
}

// Read returns unread messages on the given channels (default: the session's
// channels), oldest first, and advances the cursors unless Peek.
func (s *Service) Read(ctx context.Context, r ReadRequest) ([]store.Message, error) {
	if r.Session == "" {
		return nil, invalid("session required")
	}
	if r.Limit <= 0 || r.Limit > 500 {
		r.Limit = 100
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readLocked(ctx, r)
}

func (s *Service) readLocked(ctx context.Context, r ReadRequest) ([]store.Message, error) {
	chs, err := s.channelsFor(ctx, r)
	if err != nil {
		return nil, err
	}
	var me store.Session
	if r.Attention || !r.IncludeOwn || r.SkipContinuityProgress {
		me, _ = s.st.GetSession(ctx, r.Session)
		if me.ID == "" {
			me.ID = r.Session
		}
	}
	out := []store.Message{}
	for _, ch := range chs {
		cur, err := s.cursorLocked(ctx, r.Session, ch)
		if err != nil {
			return nil, err
		}
		attnCur, err := s.attnCursorLocked(ctx, r.Session, ch, cur)
		if err != nil {
			return nil, err
		}
		from := cur
		if r.Attention {
			from = attnCur
		}
		msgs, err := s.st.MessagesAfter(ctx, ch, from, r.Limit)
		if err != nil {
			return nil, err
		}
		if len(msgs) == 0 {
			continue
		}
		last := msgs[len(msgs)-1].Seq
		for _, m := range msgs {
			own := m.SessionID == r.Session || (m.Kind == "event" && eventSession(m) == r.Session)
			if own && !r.IncludeOwn {
				continue
			}
			if r.SkipLeaseEvents && m.Kind == "event" && isLeaseEvent(m) {
				continue
			}
			if r.SkipPresenceEvents && m.Kind == "event" && isPresenceEvent(m) {
				continue
			}
			attn := !own && NeedsAttention(m, me)
			if r.SkipContinuityProgress && !attn && m.Kind == "event" && isContinuityChatter(m) {
				continue
			}
			if r.Attention && !attn {
				continue
			}
			if !r.Attention && attn && m.Seq <= attnCur {
				continue // already delivered through the attention path
			}
			out = append(out, m)
		}
		if !r.Peek {
			key := r.Session
			if r.Attention {
				key += attnSuffix
			}
			if err := s.st.SetCursor(ctx, key, ch, last); err != nil {
				return nil, err
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	labels := map[string]string{}
	for i := range out {
		id := out[i].SessionID
		if _, ok := labels[id]; !ok {
			if id == SystemSession {
				labels[id] = SystemSession
			} else {
				labels[id] = s.who(ctx, id)
			}
		}
		out[i].From = labels[id]
	}
	return out, nil
}

// cursorLocked returns the read cursor, initializing it for a new reader to
// the last message older than the join backlog window.
func (s *Service) cursorLocked(ctx context.Context, session, ch string) (int64, error) {
	cur, ok, err := s.st.GetCursor(ctx, session, ch)
	if err != nil || ok {
		return cur, err
	}
	cur, err = s.st.SeqBefore(ctx, ch, s.now().Add(-s.Config().JoinBacklog.Duration))
	if err != nil {
		return 0, err
	}
	return cur, s.st.SetCursor(ctx, session, ch, cur)
}

func (s *Service) attnCursorLocked(ctx context.Context, session, ch string, main int64) (int64, error) {
	cur, ok, err := s.st.GetCursor(ctx, session+attnSuffix, ch)
	if err != nil {
		return 0, err
	}
	if !ok || cur < main {
		return main, nil
	}
	return cur, nil
}

// eventSession returns the session an auto-posted event is about.
func eventSession(m store.Message) string {
	var meta struct {
		Session string `json:"session"`
	}
	_ = json.Unmarshal(m.Meta, &meta)
	return meta.Session
}

func isPresenceEvent(m store.Message) bool {
	var meta struct {
		Event string `json:"event"`
	}
	_ = json.Unmarshal(m.Meta, &meta)
	return strings.HasPrefix(meta.Event, "session.")
}

func isContinuityChatter(m store.Message) bool {
	var meta struct {
		Event string `json:"event"`
	}
	_ = json.Unmarshal(m.Meta, &meta)
	switch meta.Event {
	case "continuity.item.progress", "continuity.item.claimed", "continuity.joined", "continuity.left":
		return true
	}
	return false
}

func isLeaseEvent(m store.Message) bool {
	var meta struct {
		Event string `json:"event"`
	}
	_ = json.Unmarshal(m.Meta, &meta)
	return strings.HasPrefix(meta.Event, "lease.")
}

// NeedsAttention reports whether m is a request or is addressed to me
// (meta.to equals my id or label, or the body mentions @label / @shortid).
func NeedsAttention(m store.Message, me store.Session) bool {
	if m.Kind == "request" {
		return true
	}
	var meta struct {
		To any `json:"to"`
	}
	_ = json.Unmarshal(m.Meta, &meta)
	match := func(v string) bool {
		return v != "" && (v == me.ID || (me.Label != "" && v == me.Label) || v == ShortID(me.ID))
	}
	switch to := meta.To.(type) {
	case string:
		if match(to) {
			return true
		}
	case []any:
		for _, x := range to {
			if str, ok := x.(string); ok && match(str) {
				return true
			}
		}
	}
	if me.Label != "" && containsMention(m.Body, me.Label) {
		return true
	}
	return me.ID != "" && containsMention(m.Body, ShortID(me.ID))
}

func containsMention(body, name string) bool {
	needle := "@" + name
	for i := 0; ; {
		j := strings.Index(body[i:], needle)
		if j < 0 {
			return false
		}
		end := i + j + len(needle)
		if end == len(body) || !isNameChar(body[end]) {
			return true
		}
		i = end
	}
}

func isNameChar(b byte) bool {
	return b == '-' || b == '_' || b == '#' || b == '.' || b == '@' ||
		(b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// History returns the last limit messages on channels (default: the session's
// channels, else global), oldest first, without touching any cursor.
func (s *Service) History(ctx context.Context, session string, channels []string, limit int) ([]store.Message, error) {
	if limit <= 0 || limit > 1000 {
		limit = 20
	}
	chs, err := s.channelsFor(ctx, ReadRequest{Session: session, Channels: channels})
	if err != nil {
		return nil, err
	}
	out, err := s.st.RecentMessages(ctx, chs, limit)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].SessionID == SystemSession {
			out[i].From = SystemSession
		} else {
			out[i].From = s.who(ctx, out[i].SessionID)
		}
	}
	if out == nil {
		out = []store.Message{}
	}
	return out, nil
}

// Wait blocks until there are unread messages for r or timeout passes, then
// behaves like Read. It returns an empty slice on timeout.
func (s *Service) Wait(ctx context.Context, r ReadRequest, timeout time.Duration) ([]store.Message, error) {
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		ch := s.waitCh() // grab before reading so no post is missed
		msgs, err := s.Read(ctx, r)
		if err != nil || len(msgs) > 0 {
			return msgs, err
		}
		select {
		case <-ch:
		case <-deadline.C:
			return []store.Message{}, nil
		case <-ctx.Done():
			return []store.Message{}, ctx.Err()
		case <-s.stop:
			return []store.Message{}, nil
		}
	}
}

// ---------- notes ----------

// NoteSetRequest writes a note.
type NoteSetRequest struct {
	Key     string          `json:"key"`
	Value   string          `json:"value"`
	Meta    json.RawMessage `json:"meta,omitempty"`
	Session string          `json:"session"`
	// IfVersion: nil = unconditional, 0 = create only, n = must currently be n.
	IfVersion  *int64  `json:"if_version,omitempty"`
	TTLSeconds float64 `json:"ttl_seconds,omitempty"`
}

// ConflictError carries the current version on optimistic-concurrency failure.
type ConflictError struct {
	Key     string
	Current int64
	Wanted  int64
}

func (e *ConflictError) Error() string {
	if e.Wanted == 0 {
		return fmt.Sprintf("conflict: note %q already exists (version %d); pass if_version=%d to overwrite", e.Key, e.Current, e.Current)
	}
	if e.Current == 0 {
		return fmt.Sprintf("conflict: note %q does not exist (you sent if_version=%d)", e.Key, e.Wanted)
	}
	return fmt.Sprintf("conflict: note %q is at version %d, you sent if_version=%d; re-read it and retry", e.Key, e.Current, e.Wanted)
}

// Unwrap lets errors.Is(err, ErrConflict) work.
func (e *ConflictError) Unwrap() error { return ErrConflict }

// NoteSet writes a note with optimistic concurrency.
func (s *Service) NoteSet(ctx context.Context, r NoteSetRequest) (store.Note, error) {
	ch := channelOf(r.Key)
	if ch == "" {
		return store.Note{}, invalid("key must look like <channel>/<path>, e.g. proj:x/owner/src")
	}
	if strings.HasSuffix(r.Key, "/") {
		return store.Note{}, invalid("key must not end with /")
	}
	if r.Session == "" {
		return store.Note{}, invalid("session required")
	}
	if len(r.Value) > 64*1024 {
		return store.Note{}, invalid("value too long (max 64KiB)")
	}
	if len(r.Meta) > 0 && !json.Valid(r.Meta) {
		return store.Note{}, invalid("meta must be JSON")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	cur, err := s.st.GetNote(ctx, r.Key, now)
	var curVer int64
	if err == nil {
		curVer = cur.Version
	} else if !errors.Is(err, store.ErrNotFound) {
		return store.Note{}, err
	}
	if r.IfVersion != nil && *r.IfVersion != curVer {
		return store.Note{}, &ConflictError{Key: r.Key, Current: curVer, Wanted: *r.IfVersion}
	}
	raw, err := s.st.RawNoteVersion(ctx, r.Key)
	if err != nil {
		return store.Note{}, err
	}
	n := store.Note{Key: r.Key, Channel: ch, Value: r.Value, Meta: r.Meta, UpdatedBy: r.Session, UpdatedAt: now, Version: raw + 1}
	if r.TTLSeconds > 0 {
		exp := now.Add(time.Duration(r.TTLSeconds * float64(time.Second)))
		n.ExpiresAt = &exp
	}
	if err := s.st.PutNote(ctx, n); err != nil {
		return store.Note{}, err
	}
	if len(n.Meta) == 0 {
		n.Meta = json.RawMessage(`{}`)
	}
	s.eventLocked(ctx, ch, fmt.Sprintf("note %s set by %s (v%d)", r.Key, s.who(ctx, r.Session), n.Version),
		map[string]any{"event": "note.set", "key": r.Key, "version": n.Version, "session": r.Session})
	return n, nil
}

// NoteGet returns a live note.
func (s *Service) NoteGet(ctx context.Context, key string) (store.Note, error) {
	n, err := s.st.GetNote(ctx, key, s.now())
	if errors.Is(err, store.ErrNotFound) {
		return n, ErrNotFound
	}
	return n, err
}

// NoteList lists live notes under prefix.
func (s *Service) NoteList(ctx context.Context, prefix string, limit int) ([]store.Note, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	out, err := s.st.ListNotes(ctx, prefix, s.now(), limit)
	if out == nil {
		out = []store.Note{}
	}
	return out, err
}

// NoteDelete deletes a note; ifVersion nil = unconditional.
func (s *Service) NoteDelete(ctx context.Context, key, session string, ifVersion *int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.st.GetNote(ctx, key, s.now())
	if errors.Is(err, store.ErrNotFound) {
		if ifVersion != nil && *ifVersion != 0 {
			return &ConflictError{Key: key, Current: 0, Wanted: *ifVersion}
		}
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if ifVersion != nil && *ifVersion != cur.Version {
		return &ConflictError{Key: key, Current: cur.Version, Wanted: *ifVersion}
	}
	if err := s.st.DeleteNote(ctx, key); err != nil {
		return err
	}
	s.eventLocked(ctx, cur.Channel, fmt.Sprintf("note %s deleted by %s", key, s.who(ctx, session)),
		map[string]any{"event": "note.deleted", "key": key, "session": session})
	return nil
}
