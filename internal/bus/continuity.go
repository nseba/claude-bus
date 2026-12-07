package bus

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nseba/claude-bus/internal/store"
)

// A continuity is a persistent work queue that one or more sessions drain
// together. It starts from a plan (items with dependencies), can grow while it
// runs, survives session and daemon restarts, and can be paused and resumed.
//
// Items form a DAG: an item is "ready" once it is pending and every dependency
// is done or skipped. Sessions claim ready items with ContinuityNext, report
// with ContinuityProgress and close them with ContinuityFinish. Every change
// is written to the continuity's log and posted as an event to its channel.

var (
	contIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,47}$`)
	itemIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,31}$`)
)

// Limits on what a continuity may hold.
const (
	maxContinuityItems = 500
	maxItemText        = 16 * 1024
)

// ItemSpec describes a new item.
type ItemSpec struct {
	// ID is optional; items get i1, i2, … when it is empty.
	ID     string   `json:"id,omitempty"`
	Title  string   `json:"title"`
	Detail string   `json:"detail,omitempty"`
	Deps   []string `json:"deps,omitempty"`
	// Assignee restricts who may claim the item: a session id or label
	// (optionally written @label), or proj:<name> for any session of that
	// project. Empty means anyone.
	Assignee string `json:"assignee,omitempty"`
}

// ContinuityCounts summarizes item states. Ready is the subset of Pending
// whose dependencies are satisfied.
type ContinuityCounts struct {
	Total      int `json:"total"`
	Pending    int `json:"pending"`
	Ready      int `json:"ready"`
	InProgress int `json:"in_progress"`
	Done       int `json:"done"`
	Failed     int `json:"failed"`
	Blocked    int `json:"blocked"`
	Skipped    int `json:"skipped"`
}

// String renders the counts on one line.
func (c ContinuityCounts) String() string {
	parts := []string{fmt.Sprintf("%d/%d done", c.Done+c.Skipped, c.Total)}
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(c.InProgress, "in progress")
	add(c.Ready, "ready")
	add(c.Pending-c.Ready, "waiting")
	add(c.Blocked, "blocked")
	add(c.Failed, "failed")
	return strings.Join(parts, ", ")
}

// MemberView is a member with its presence.
type MemberView struct {
	store.ContinuityMember
	Live bool `json:"live"`
}

// ContinuityView is a continuity with its queue.
type ContinuityView struct {
	store.Continuity
	Counts  ContinuityCounts       `json:"counts"`
	Items   []store.ContinuityItem `json:"items"`
	Members []MemberView           `json:"members"`
	Log     []store.ContinuityLog  `json:"log,omitempty"`
}

// contState is a continuity loaded for a mutation.
type contState struct {
	c     store.Continuity
	items []store.ContinuityItem
	ready map[string]bool // readiness when loaded, to detect newly ready items
}

func (st *contState) item(id string) *store.ContinuityItem {
	for i := range st.items {
		if st.items[i].ID == id {
			return &st.items[i]
		}
	}
	return nil
}

func terminal(status string) bool { return status == store.ItemDone || status == store.ItemSkipped }

// deriveItems fills Ready and Wave. Wave is the item's depth in the
// dependency graph: items in the same wave can run in parallel.
func deriveItems(items []store.ContinuityItem) {
	idx := map[string]int{}
	for i := range items {
		idx[items[i].ID] = i
	}
	depth := map[string]int{}
	var walk func(id string, seen map[string]bool) int
	walk = func(id string, seen map[string]bool) int {
		if d, ok := depth[id]; ok {
			return d
		}
		if seen[id] {
			return 0 // cycle; validation prevents it, never loop
		}
		seen[id] = true
		d := 0
		for _, dep := range items[idx[id]].Deps {
			if _, ok := idx[dep]; ok {
				if x := walk(dep, seen) + 1; x > d {
					d = x
				}
			}
		}
		depth[id] = d
		return d
	}
	for i := range items {
		it := &items[i]
		it.Wave = walk(it.ID, map[string]bool{})
		it.Ready = false
		if it.Status != store.ItemPending {
			continue
		}
		it.Ready = true
		for _, dep := range it.Deps {
			if j, ok := idx[dep]; ok && !terminal(items[j].Status) {
				it.Ready = false
				break
			}
		}
	}
}

func countItems(items []store.ContinuityItem) ContinuityCounts {
	var c ContinuityCounts
	for _, it := range items {
		c.Total++
		switch it.Status {
		case store.ItemPending:
			c.Pending++
			if it.Ready {
				c.Ready++
			}
		case store.ItemInProgress:
			c.InProgress++
		case store.ItemDone:
			c.Done++
		case store.ItemFailed:
			c.Failed++
		case store.ItemBlocked:
			c.Blocked++
		case store.ItemSkipped:
			c.Skipped++
		}
	}
	return c
}

func (s *Service) contLoadLocked(ctx context.Context, id string) (*contState, error) {
	c, err := s.st.GetContinuity(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, fmt.Errorf("%w: no continuity %q (list them with `claude-bus continuity list`)", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	items, err := s.st.Items(ctx, id)
	if err != nil {
		return nil, err
	}
	deriveItems(items)
	st := &contState{c: c, items: items, ready: map[string]bool{}}
	for _, it := range items {
		st.ready[it.ID] = it.Ready
	}
	return st, nil
}

func (s *Service) contViewLocked(ctx context.Context, st *contState, logLimit int) (ContinuityView, error) {
	deriveItems(st.items)
	v := ContinuityView{Continuity: st.c, Counts: countItems(st.items), Items: st.items, Members: []MemberView{}}
	ms, err := s.st.Members(ctx, st.c.ID)
	if err != nil {
		return v, err
	}
	for _, m := range ms {
		v.Members = append(v.Members, MemberView{ContinuityMember: m, Live: m.LeftAt == nil && s.liveLocked(ctx, m.Session)})
	}
	if logLimit > 0 {
		if v.Log, err = s.st.ContinuityLogTail(ctx, st.c.ID, "", logLimit); err != nil {
			return v, err
		}
	}
	return v, nil
}

func (s *Service) liveLocked(ctx context.Context, session string) bool {
	sess, err := s.st.GetSession(ctx, session)
	return err == nil && sess.EndedAt == nil && s.now().Sub(sess.LastSeenAt) <= s.Config().PresenceTTL.Duration
}

func (s *Service) contLogLocked(ctx context.Context, cid, item, session, kind, text string) {
	label := ""
	if session != "" {
		label = s.who(ctx, session)
	}
	if err := s.st.AppendContinuityLog(ctx, store.ContinuityLog{Continuity: cid, Item: item, Session: session, Label: label, Kind: kind, Text: text, At: s.now()}); err != nil {
		s.log.Warn("continuity log", "err", err)
	}
}

// contEventLocked posts a continuity event to its channel. `to` addresses
// sessions that must notice it promptly (it reaches them through the
// attention path of the PostToolUse hook).
func (s *Service) contEventLocked(ctx context.Context, c store.Continuity, event, item, session, body string, to []string) {
	meta := map[string]any{"event": "continuity." + event, "continuity": c.ID}
	if item != "" {
		meta["item"] = item
	}
	if session != "" {
		meta["session"] = session
	}
	if len(to) > 0 {
		meta["to"] = to
	}
	s.eventLocked(ctx, c.Channel, "continuity "+c.ID+": "+body, meta)
}

// contSettleLocked finishes a mutation: it announces items that became ready
// for a specific assignee, closes the continuity when everything is done (or
// reopens it when work was added), bumps the revision and wakes waiters.
func (s *Service) contSettleLocked(ctx context.Context, st *contState, session string) error {
	deriveItems(st.items)
	for _, it := range st.items {
		if it.Ready && !st.ready[it.ID] && it.Assignee != "" {
			if to := s.assigneeTargetsLocked(ctx, it.Assignee, session); len(to) > 0 {
				s.contEventLocked(ctx, st.c, "item.ready", it.ID, session,
					fmt.Sprintf("%s %q is ready for %s; claim it with `claude-bus continuity next %s`", it.ID, it.Title, it.Assignee, st.c.ID), to)
			}
		}
	}
	for _, it := range st.items {
		st.ready[it.ID] = it.Ready
	}
	counts := countItems(st.items)
	allDone := counts.Total > 0 && counts.Done+counts.Skipped == counts.Total
	switch {
	case allDone && st.c.Status == store.ContinuityActive:
		st.c.Status, st.c.StatusNote = store.ContinuityDone, ""
		s.contLogLocked(ctx, st.c.ID, "", session, "completed", counts.String())
		s.contEventLocked(ctx, st.c, "completed", "", "", fmt.Sprintf("complete, all %d items done", counts.Total), s.memberIDsLocked(ctx, st.c.ID, ""))
	case !allDone && st.c.Status == store.ContinuityDone:
		st.c.Status = store.ContinuityActive
		s.contLogLocked(ctx, st.c.ID, "", session, "reopened", "")
		s.contEventLocked(ctx, st.c, "reopened", "", session, "reopened, "+counts.String(), s.memberIDsLocked(ctx, st.c.ID, session))
	}
	st.c.Rev++
	st.c.UpdatedAt = s.now()
	if err := s.st.PutContinuity(ctx, st.c); err != nil {
		return err
	}
	s.notifyLocked()
	return nil
}

func (s *Service) memberIDsLocked(ctx context.Context, cid, except string) []string {
	ms, _ := s.st.Members(ctx, cid)
	out := []string{}
	for _, m := range ms {
		if m.LeftAt == nil && m.Session != except {
			out = append(out, m.Session)
		}
	}
	return out
}

func isHuman(session string) bool { return strings.HasPrefix(session, "human:") }

func normAssignee(a string) string { return strings.TrimPrefix(strings.TrimSpace(a), "@") }

// assigneeMatches reports whether me may claim an item assigned to a.
func assigneeMatches(a string, me store.Session) bool {
	a = normAssignee(a)
	if a == "" {
		return true
	}
	if p, ok := strings.CutPrefix(a, "proj:"); ok {
		return p == me.Project
	}
	return a == me.ID || (me.Label != "" && a == me.Label) || a == ShortID(me.ID)
}

// assigneeTargetsLocked resolves an assignee to the live sessions it means.
func (s *Service) assigneeTargetsLocked(ctx context.Context, a, except string) []string {
	a = normAssignee(a)
	if a == "" {
		return nil
	}
	live, err := s.st.LiveSessions(ctx, s.now().Add(-s.Config().PresenceTTL.Duration), "")
	if err != nil {
		return nil
	}
	out := []string{}
	for _, x := range live {
		if x.ID != except && assigneeMatches(a, x) {
			out = append(out, x.ID)
		}
	}
	return out
}

func (s *Service) meLocked(ctx context.Context, session string) store.Session {
	me, err := s.st.GetSession(ctx, session)
	if err != nil {
		me = store.Session{ID: session}
	}
	return me
}

// ---------- create / read ----------

// ContinuityCreateRequest creates a continuity from a plan.
type ContinuityCreateRequest struct {
	// ID is optional; it is derived from the title when empty.
	ID string `json:"id,omitempty"`
	// Channel defaults to the creator's project channel, else global.
	Channel string     `json:"channel,omitempty"`
	Title   string     `json:"title"`
	Goal    string     `json:"goal,omitempty"`
	Session string     `json:"session"`
	Items   []ItemSpec `json:"items,omitempty"`
	// NoJoin keeps the creating session from becoming a member.
	NoJoin bool `json:"no_join,omitempty"`
}

func slug(title string) string {
	var b strings.Builder
	dash := true
	for _, r := range strings.ToLower(title) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			dash = false
		case !dash:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 32 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

// ContinuityCreate creates a continuity. The creating session joins it.
func (s *Service) ContinuityCreate(ctx context.Context, r ContinuityCreateRequest) (ContinuityView, error) {
	if r.Session == "" {
		return ContinuityView{}, invalid("session required")
	}
	r.Title = strings.TrimSpace(r.Title)
	if r.Title == "" {
		return ContinuityView{}, invalid("title required")
	}
	if len(r.Goal) > maxItemText {
		return ContinuityView{}, invalid("goal too long (max 16KiB)")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	me := s.meLocked(ctx, r.Session)
	if r.Channel == "" {
		r.Channel = "global"
		chs, _ := s.st.SessionChannels(ctx, r.Session)
		for _, c := range chs {
			if strings.HasPrefix(c, "proj:") {
				r.Channel = c
				break
			}
		}
	}
	if !ValidChannel(r.Channel) {
		return ContinuityView{}, invalid("bad channel %q", r.Channel)
	}
	if r.ID == "" {
		base := slug(r.Title)
		if base == "" {
			base = "continuity"
		}
		r.ID = base
		for n := 2; ; n++ {
			if _, err := s.st.GetContinuity(ctx, r.ID); errors.Is(err, store.ErrNotFound) {
				break
			} else if err != nil {
				return ContinuityView{}, err
			}
			r.ID = fmt.Sprintf("%s-%d", base, n)
		}
	}
	if !contIDRe.MatchString(r.ID) {
		return ContinuityView{}, invalid("bad continuity id %q (lowercase letters, digits, . _ -; max 48)", r.ID)
	}
	if _, err := s.st.GetContinuity(ctx, r.ID); err == nil {
		return ContinuityView{}, fmt.Errorf("%w: continuity %q already exists; resume it or pick another id", ErrConflict, r.ID)
	} else if !errors.Is(err, store.ErrNotFound) {
		return ContinuityView{}, err
	}
	now := s.now()
	st := &contState{c: store.Continuity{ID: r.ID, Channel: r.Channel, Title: r.Title, Goal: r.Goal, Status: store.ContinuityActive,
		CreatedBy: r.Session, CreatedAt: now, UpdatedAt: now, Rev: 0, NextItem: 1}, ready: map[string]bool{}}
	// Validate the plan before anything is written.
	added, err := planItems(st, r.Session, r.Items, now)
	if err != nil {
		return ContinuityView{}, err
	}
	if err := s.st.PutContinuity(ctx, st.c); err != nil {
		return ContinuityView{}, err
	}
	for _, it := range added {
		if err := s.st.PutItem(ctx, it); err != nil {
			return ContinuityView{}, err
		}
	}
	deriveItems(st.items)
	for _, it := range st.items {
		st.ready[it.ID] = it.Ready && it.Assignee == "" // announce assigned ready items below
	}
	s.contLogLocked(ctx, st.c.ID, "", r.Session, "created", fmt.Sprintf("%s (%d items)", r.Title, len(added)))
	s.contEventLocked(ctx, st.c, "created", "", r.Session,
		fmt.Sprintf("created by %s: %s (%d items). Join with `claude-bus continuity join %s`", s.who(ctx, r.Session), r.Title, len(added), st.c.ID), nil)
	if !r.NoJoin && me.Label != "" {
		if err := s.joinLocked(ctx, st, r.Session, true, false); err != nil {
			return ContinuityView{}, err
		}
	}
	if err := s.contSettleLocked(ctx, st, r.Session); err != nil {
		return ContinuityView{}, err
	}
	return s.contViewLocked(ctx, st, 0)
}

// planItems validates specs against st and appends the new items to st.items.
// It returns the new items; nothing is persisted.
func planItems(st *contState, session string, specs []ItemSpec, now time.Time) ([]store.ContinuityItem, error) {
	if len(st.items)+len(specs) > maxContinuityItems {
		return nil, invalid("too many items (max %d)", maxContinuityItems)
	}
	known := map[string]bool{}
	var pos int64
	for _, it := range st.items {
		known[it.ID] = true
		if it.Pos > pos {
			pos = it.Pos
		}
	}
	// Assign ids first so items of one batch can depend on each other.
	ids := make([]string, len(specs))
	for i, sp := range specs {
		id := strings.TrimSpace(sp.ID)
		if id == "" {
			for {
				id = fmt.Sprintf("i%d", st.c.NextItem)
				st.c.NextItem++
				if !known[id] {
					break
				}
			}
		} else if !itemIDRe.MatchString(id) {
			return nil, invalid("bad item id %q (letters, digits, . _ -; max 32)", id)
		}
		if known[id] {
			return nil, invalid("duplicate item id %q", id)
		}
		known[id] = true
		ids[i] = id
	}
	base := len(st.items)
	for i, sp := range specs {
		title := strings.TrimSpace(sp.Title)
		if title == "" {
			return nil, invalid("item %s: title required", ids[i])
		}
		if len(title) > 300 {
			return nil, invalid("item %s: title too long (max 300)", ids[i])
		}
		if len(sp.Detail) > maxItemText {
			return nil, invalid("item %s: detail too long (max 16KiB)", ids[i])
		}
		deps, err := cleanDeps(ids[i], sp.Deps, known)
		if err != nil {
			return nil, err
		}
		pos++
		st.items = append(st.items, store.ContinuityItem{Continuity: st.c.ID, ID: ids[i], Pos: pos, Title: title, Detail: sp.Detail,
			Status: store.ItemPending, Deps: deps, Assignee: normAssignee(sp.Assignee), CreatedBy: session, CreatedAt: now, UpdatedAt: now})
	}
	if id := findCycle(st.items); id != "" {
		st.items = st.items[:base]
		return nil, invalid("dependency cycle through item %q", id)
	}
	return append([]store.ContinuityItem(nil), st.items[base:]...), nil
}

func cleanDeps(id string, deps []string, known map[string]bool) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, d := range deps {
		d = strings.TrimSpace(d)
		if d == "" || seen[d] {
			continue
		}
		if d == id {
			return nil, invalid("item %s depends on itself", id)
		}
		if !known[d] {
			return nil, invalid("item %s depends on unknown item %q", id, d)
		}
		seen[d] = true
		out = append(out, d)
	}
	return out, nil
}

// findCycle returns an item on a dependency cycle, or "".
func findCycle(items []store.ContinuityItem) string {
	deps := map[string][]string{}
	for _, it := range items {
		deps[it.ID] = it.Deps
	}
	state := map[string]int{} // 1 = visiting, 2 = done
	var visit func(id string) string
	visit = func(id string) string {
		switch state[id] {
		case 1:
			return id
		case 2:
			return ""
		}
		state[id] = 1
		for _, d := range deps[id] {
			if _, ok := deps[d]; ok {
				if c := visit(d); c != "" {
					return c
				}
			}
		}
		state[id] = 2
		return ""
	}
	for _, it := range items {
		if c := visit(it.ID); c != "" {
			return c
		}
	}
	return ""
}

// ContinuityGet returns a continuity with its queue and the last logLimit log entries.
func (s *Service) ContinuityGet(ctx context.Context, id string, logLimit int) (ContinuityView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return ContinuityView{}, err
	}
	return s.contViewLocked(ctx, st, logLimit)
}

// ContinuityList lists continuities, most recently active first. A non-empty
// channel restricts the list; closed (done or cancelled) ones are left out
// unless all is set.
func (s *Service) ContinuityList(ctx context.Context, channel string, all bool) ([]ContinuityView, error) {
	if channel != "" && !ValidChannel(channel) {
		return nil, invalid("bad channel %q", channel)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.contListLocked(ctx, channel, func(c store.Continuity) bool {
		return all || c.Status == store.ContinuityActive || c.Status == store.ContinuityPaused
	})
}

func (s *Service) contListLocked(ctx context.Context, channel string, keep func(store.Continuity) bool) ([]ContinuityView, error) {
	cs, err := s.st.ListContinuities(ctx, channel)
	if err != nil {
		return nil, err
	}
	out := []ContinuityView{}
	for _, c := range cs {
		if !keep(c) {
			continue
		}
		st, err := s.contLoadLocked(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		v, err := s.contViewLocked(ctx, st, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// ContinuityItemLog returns the history of one item, oldest first.
func (s *Service) ContinuityItemLog(ctx context.Context, id, item string, limit int) ([]store.ContinuityLog, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	return s.st.ContinuityLogTail(ctx, id, item, limit)
}

// ---------- lifecycle ----------

// ContinuitySetStatus pauses, resumes, cancels or reopens a continuity.
// status is one of active, paused, cancelled.
func (s *Service) ContinuitySetStatus(ctx context.Context, id, session, status, note string) (ContinuityView, error) {
	if session == "" {
		return ContinuityView{}, invalid("session required")
	}
	switch status {
	case store.ContinuityActive, store.ContinuityPaused, store.ContinuityCancelled:
	default:
		return ContinuityView{}, invalid("bad status %q (active, paused or cancelled)", status)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return ContinuityView{}, err
	}
	if st.c.Status == status {
		return s.contViewLocked(ctx, st, 0)
	}
	who := s.who(ctx, session)
	st.c.Status, st.c.StatusNote = status, strings.TrimSpace(note)
	suffix := ""
	if st.c.StatusNote != "" {
		suffix = " (" + st.c.StatusNote + ")"
	}
	to := s.memberIDsLocked(ctx, id, session)
	for _, it := range st.items {
		if it.Status == store.ItemInProgress && it.Owner != session {
			to = append(to, it.Owner)
		}
	}
	switch status {
	case store.ContinuityPaused:
		s.contLogLocked(ctx, id, "", session, "paused", st.c.StatusNote)
		s.contEventLocked(ctx, st.c, "paused", "", session, fmt.Sprintf(
			"PAUSED by %s%s. If you hold an item, checkpoint it now with `claude-bus continuity release %s <item> \"<state and next steps>\"` and stop; claim nothing new.", who, suffix, id), to)
	case store.ContinuityCancelled:
		s.contLogLocked(ctx, id, "", session, "cancelled", st.c.StatusNote)
		s.contEventLocked(ctx, st.c, "cancelled", "", session, fmt.Sprintf("CANCELLED by %s%s. Stop working on it.", who, suffix), to)
	default:
		s.contLogLocked(ctx, id, "", session, "resumed", st.c.StatusNote)
		s.contEventLocked(ctx, st.c, "resumed", "", session, fmt.Sprintf(
			"RESUMED by %s%s, %s. Continue with `claude-bus continuity next %s`.", who, suffix, countItems(st.items), id), to)
	}
	if err := s.contSettleLocked(ctx, st, session); err != nil {
		return ContinuityView{}, err
	}
	return s.contViewLocked(ctx, st, 0)
}

// ContinuityDelete removes a continuity and its history.
func (s *Service) ContinuityDelete(ctx context.Context, id, session string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return err
	}
	if err := s.st.DeleteContinuity(ctx, id); err != nil {
		return err
	}
	s.contEventLocked(ctx, st.c, "deleted", "", session, "deleted by "+s.who(ctx, session), nil)
	return nil
}

// ContinuityJoin makes a session a member. A member with hold set is kept
// from stopping by the Stop hook while the continuity has work for it.
func (s *Service) ContinuityJoin(ctx context.Context, id, session string, hold bool) (ContinuityView, error) {
	if session == "" {
		return ContinuityView{}, invalid("session required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return ContinuityView{}, err
	}
	if err := s.joinLocked(ctx, st, session, hold, true); err != nil {
		return ContinuityView{}, err
	}
	if err := s.contSettleLocked(ctx, st, session); err != nil {
		return ContinuityView{}, err
	}
	return s.contViewLocked(ctx, st, 0)
}

func (s *Service) joinLocked(ctx context.Context, st *contState, session string, hold, announce bool) error {
	now := s.now()
	ms, err := s.st.Members(ctx, st.c.ID)
	if err != nil {
		return err
	}
	m := store.ContinuityMember{Continuity: st.c.ID, Session: session, JoinedAt: now}
	isNew := true
	for _, x := range ms {
		if x.Session == session {
			isNew = x.LeftAt != nil
			if !isNew {
				m.JoinedAt = x.JoinedAt
			}
		}
	}
	m.Label, m.Hold = s.who(ctx, session), hold
	if err := s.st.PutMember(ctx, m); err != nil {
		return err
	}
	if _, err := s.st.GetSession(ctx, session); err == nil {
		if err := s.st.AddSessionChannel(ctx, session, st.c.Channel, now); err != nil {
			return err
		}
	}
	if isNew {
		s.contLogLocked(ctx, st.c.ID, "", session, "joined", "")
		if announce {
			s.contEventLocked(ctx, st.c, "joined", "", session, m.Label+" joined", nil)
		}
	}
	return nil
}

// ContinuityLeave ends a session's membership and returns its claimed items
// to the queue.
func (s *Service) ContinuityLeave(ctx context.Context, id, session string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return err
	}
	ms, err := s.st.Members(ctx, id)
	if err != nil {
		return err
	}
	now := s.now()
	for _, m := range ms {
		if m.Session == session && m.LeftAt == nil {
			m.LeftAt = &now
			if err := s.st.PutMember(ctx, m); err != nil {
				return err
			}
			s.contLogLocked(ctx, id, "", session, "left", "")
			s.contEventLocked(ctx, st.c, "left", "", session, s.who(ctx, session)+" left", nil)
		}
	}
	for i := range st.items {
		it := &st.items[i]
		if it.Status == store.ItemInProgress && it.Owner == session {
			if err := s.requeueLocked(ctx, st, it, session, "owner left the continuity"); err != nil {
				return err
			}
		}
	}
	return s.contSettleLocked(ctx, st, session)
}

// requeueLocked puts a claimed item back in the queue, keeping its last owner
// and progress so whoever picks it up can continue.
func (s *Service) requeueLocked(ctx context.Context, st *contState, it *store.ContinuityItem, session, why string) error {
	it.Status, it.UpdatedAt = store.ItemPending, s.now()
	if err := s.st.PutItem(ctx, *it); err != nil {
		return err
	}
	s.contLogLocked(ctx, st.c.ID, it.ID, session, "released", why)
	s.contEventLocked(ctx, st.c, "item.released", it.ID, session, fmt.Sprintf("%s %q is back in the queue: %s", it.ID, it.Title, oneLine(why, 200)), nil)
	return nil
}

// ---------- items ----------

// ContinuityAdd appends items to the queue. Adding to a finished continuity reopens it.
func (s *Service) ContinuityAdd(ctx context.Context, id, session string, specs []ItemSpec) ([]store.ContinuityItem, error) {
	if session == "" {
		return nil, invalid("session required")
	}
	if len(specs) == 0 {
		return nil, invalid("no items")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return nil, err
	}
	if st.c.Status == store.ContinuityCancelled {
		return nil, invalid("continuity %s is cancelled", id)
	}
	added, err := planItems(st, session, specs, s.now())
	if err != nil {
		return nil, err
	}
	who := s.who(ctx, session)
	for _, it := range added {
		if err := s.st.PutItem(ctx, it); err != nil {
			return nil, err
		}
		desc := it.Title
		if len(it.Deps) > 0 {
			desc += " (after " + strings.Join(it.Deps, ", ") + ")"
		}
		if it.Assignee != "" {
			desc += " for " + it.Assignee
		}
		s.contLogLocked(ctx, id, it.ID, session, "added", desc)
		s.contEventLocked(ctx, st.c, "item.added", it.ID, session, fmt.Sprintf("%s added %s: %s", who, it.ID, desc), nil)
	}
	if err := s.contSettleLocked(ctx, st, session); err != nil {
		return nil, err
	}
	out := []store.ContinuityItem{}
	for _, a := range added {
		out = append(out, *st.item(a.ID))
	}
	return out, nil
}

// ItemPatch changes an item. Nil fields are left alone.
type ItemPatch struct {
	Session  string    `json:"session"`
	Title    *string   `json:"title,omitempty"`
	Detail   *string   `json:"detail,omitempty"`
	Deps     *[]string `json:"deps,omitempty"`
	Assignee *string   `json:"assignee,omitempty"`
	// Status may be set to pending (retry, unblock, reopen or force-release),
	// skipped or blocked.
	Status *string `json:"status,omitempty"`
}

// ContinuityEdit changes an item's plan fields or resets its status.
func (s *Service) ContinuityEdit(ctx context.Context, id, itemID string, p ItemPatch) (store.ContinuityItem, error) {
	if p.Session == "" {
		return store.ContinuityItem{}, invalid("session required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return store.ContinuityItem{}, err
	}
	it := st.item(itemID)
	if it == nil {
		return store.ContinuityItem{}, fmt.Errorf("%w: continuity %s has no item %q", ErrNotFound, id, itemID)
	}
	changes := []string{}
	if p.Title != nil && strings.TrimSpace(*p.Title) != "" && *p.Title != it.Title {
		it.Title = strings.TrimSpace(*p.Title)
		changes = append(changes, "title")
	}
	if p.Detail != nil && *p.Detail != it.Detail {
		if len(*p.Detail) > maxItemText {
			return store.ContinuityItem{}, invalid("detail too long (max 16KiB)")
		}
		it.Detail = *p.Detail
		changes = append(changes, "detail")
	}
	if p.Deps != nil {
		known := map[string]bool{}
		for _, x := range st.items {
			known[x.ID] = true
		}
		deps, err := cleanDeps(it.ID, *p.Deps, known)
		if err != nil {
			return store.ContinuityItem{}, err
		}
		old := it.Deps
		it.Deps = deps
		if c := findCycle(st.items); c != "" {
			it.Deps = old
			return store.ContinuityItem{}, invalid("dependency cycle through item %q", c)
		}
		changes = append(changes, "deps → "+strings.Join(deps, ", "))
	}
	if p.Assignee != nil && normAssignee(*p.Assignee) != it.Assignee {
		it.Assignee = normAssignee(*p.Assignee)
		st.ready[it.ID] = false // announce to the new assignee if it is ready
		if it.Assignee == "" {
			changes = append(changes, "unassigned")
		} else {
			changes = append(changes, "assigned to "+it.Assignee)
		}
	}
	if p.Status != nil && *p.Status != it.Status {
		switch *p.Status {
		case store.ItemPending, store.ItemSkipped, store.ItemBlocked:
		default:
			return store.ContinuityItem{}, invalid("status can be set to pending, skipped or blocked (use done/fail to close an item)")
		}
		if it.Status == store.ItemInProgress && it.Owner != p.Session && !isHuman(p.Session) {
			return store.ContinuityItem{}, fmt.Errorf("%w: item %s is held by %s", ErrConflict, it.ID, it.OwnerLabel)
		}
		changes = append(changes, it.Status+" → "+*p.Status)
		it.Status = *p.Status
		it.FinishedAt = nil
		if terminal(it.Status) {
			now := s.now()
			it.FinishedAt = &now
		}
	}
	if len(changes) == 0 {
		return *it, nil
	}
	it.UpdatedAt = s.now()
	if err := s.st.PutItem(ctx, *it); err != nil {
		return store.ContinuityItem{}, err
	}
	s.contLogLocked(ctx, id, it.ID, p.Session, "edited", strings.Join(changes, "; "))
	s.contEventLocked(ctx, st.c, "item.edited", it.ID, p.Session,
		fmt.Sprintf("%s changed %s %q: %s", s.who(ctx, p.Session), it.ID, it.Title, strings.Join(changes, "; ")), nil)
	if err := s.contSettleLocked(ctx, st, p.Session); err != nil {
		return store.ContinuityItem{}, err
	}
	return *st.item(itemID), nil
}

// ContinuityRemove deletes an item nobody is working on. Items that depend on
// it lose that dependency.
func (s *Service) ContinuityRemove(ctx context.Context, id, itemID, session string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return err
	}
	it := st.item(itemID)
	if it == nil {
		return fmt.Errorf("%w: continuity %s has no item %q", ErrNotFound, id, itemID)
	}
	if it.Status == store.ItemInProgress {
		return fmt.Errorf("%w: item %s is in progress (held by %s); release it first", ErrConflict, it.ID, it.OwnerLabel)
	}
	title := it.Title
	if err := s.st.DeleteItem(ctx, id, itemID); err != nil {
		return err
	}
	kept := st.items[:0]
	for _, x := range st.items {
		if x.ID == itemID {
			continue
		}
		deps := []string{}
		for _, d := range x.Deps {
			if d != itemID {
				deps = append(deps, d)
			}
		}
		if len(deps) != len(x.Deps) {
			x.Deps = deps
			if err := s.st.PutItem(ctx, x); err != nil {
				return err
			}
		}
		kept = append(kept, x)
	}
	st.items = kept
	s.contLogLocked(ctx, id, itemID, session, "removed", title)
	s.contEventLocked(ctx, st.c, "item.removed", itemID, session, fmt.Sprintf("%s removed %s %q", s.who(ctx, session), itemID, title), nil)
	return s.contSettleLocked(ctx, st, session)
}

// NextRequest claims the next item for a session.
type NextRequest struct {
	Session string `json:"session"`
	// Item claims a specific item instead of the next one in line.
	Item string `json:"item,omitempty"`
	// WaitSeconds blocks until an item can be claimed, the continuity stops
	// or the wait ends (max 600).
	WaitSeconds float64 `json:"wait_seconds,omitempty"`
	// NoHold joins without the Stop-hook hold (only used when joining).
	NoHold bool `json:"no_hold,omitempty"`
}

// DepResult is the outcome of a dependency, handed to whoever claims an item.
type DepResult struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	By     string `json:"by,omitempty"`
	Result string `json:"result,omitempty"`
}

// NextResponse is the outcome of ContinuityNext.
type NextResponse struct {
	// Status: claimed (a new item is yours), resumed (you already held this
	// one), waiting (nothing for you yet, others are working), stalled
	// (remaining items are blocked or failed), done, paused or cancelled.
	Status string                 `json:"status"`
	Item   *store.ContinuityItem  `json:"item,omitempty"`
	Inputs []DepResult            `json:"inputs,omitempty"`
	Log    []store.ContinuityLog  `json:"log,omitempty"`
	Hint   string                 `json:"hint,omitempty"`
	ID     string                 `json:"continuity"`
	Title  string                 `json:"title"`
	Goal   string                 `json:"goal,omitempty"`
	Counts ContinuityCounts       `json:"counts"`
	Others []store.ContinuityItem `json:"others,omitempty"` // in progress elsewhere
}

// ContinuityNext claims the next ready item for the session, in this order:
// an item it already holds, an interrupted item it worked on before, an item
// assigned to it, then the first unassigned ready item. The session becomes a
// member if it isn't one.
func (s *Service) ContinuityNext(ctx context.Context, id string, r NextRequest) (NextResponse, error) {
	if r.Session == "" {
		return NextResponse{}, invalid("session required")
	}
	wait := time.Duration(r.WaitSeconds * float64(time.Second))
	if wait > 10*time.Minute {
		wait = 10 * time.Minute
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		ch := s.waitCh()
		resp, err := s.nextOnce(ctx, id, r)
		if err != nil || wait <= 0 || resp.Status != "waiting" {
			return resp, err
		}
		select {
		case <-ch:
		case <-deadline.C:
			return resp, nil
		case <-ctx.Done():
			return resp, ctx.Err()
		case <-s.stop:
			return resp, nil
		}
	}
}

func (s *Service) nextOnce(ctx context.Context, id string, r NextRequest) (NextResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return NextResponse{}, err
	}
	me := s.meLocked(ctx, r.Session)
	_, _ = s.st.Touch(ctx, r.Session, "", s.now())
	resp := NextResponse{ID: st.c.ID, Title: st.c.Title, Goal: st.c.Goal, Counts: countItems(st.items)}
	for _, it := range st.items {
		if it.Status == store.ItemInProgress && it.Owner != r.Session {
			resp.Others = append(resp.Others, it)
		}
	}
	switch st.c.Status {
	case store.ContinuityPaused, store.ContinuityCancelled:
		resp.Status = st.c.Status
		resp.Hint = "The continuity is " + st.c.Status
		if st.c.StatusNote != "" {
			resp.Hint += " (" + st.c.StatusNote + ")"
		}
		resp.Hint += ". Claim nothing; checkpoint any item you hold and stop."
		return resp, nil
	}
	// Membership comes with asking for work.
	member := false
	if ms, err := s.st.Memberships(ctx, r.Session); err == nil {
		for _, m := range ms {
			member = member || m.Continuity == id
		}
	}
	joined := false
	if !member && me.Label != "" {
		if err := s.joinLocked(ctx, st, r.Session, !r.NoHold, true); err != nil {
			return resp, err
		}
		joined = true
	}
	settle := func() error {
		if !joined {
			return nil
		}
		return s.contSettleLocked(ctx, st, r.Session)
	}

	var pick *store.ContinuityItem
	resumed := false
	if r.Item != "" {
		it := st.item(r.Item)
		switch {
		case it == nil:
			return resp, fmt.Errorf("%w: continuity %s has no item %q", ErrNotFound, id, r.Item)
		case it.Status == store.ItemInProgress && it.Owner == r.Session:
			pick, resumed = it, true
		case it.Status == store.ItemInProgress:
			return resp, fmt.Errorf("%w: item %s is held by %s", ErrConflict, it.ID, it.OwnerLabel)
		case it.Status != store.ItemPending:
			return resp, invalid("item %s is %s; set it back to pending first (`claude-bus continuity retry %s %s`)", it.ID, it.Status, id, it.ID)
		case !it.Ready:
			return resp, invalid("item %s is not ready: it waits for %s", it.ID, strings.Join(unmetDeps(st, it), ", "))
		default:
			pick = it
		}
	} else {
		for i := range st.items {
			if it := &st.items[i]; it.Status == store.ItemInProgress && it.Owner == r.Session {
				pick, resumed = it, true
				break
			}
		}
		if pick == nil {
			rank := func(it *store.ContinuityItem) int {
				switch {
				case it.Owner != "" && (it.Owner == me.ID || (me.Label != "" && it.OwnerLabel == me.Label)):
					return 0 // my interrupted work
				case it.Assignee != "":
					return 1 // meant for me
				case it.Owner != "":
					return 2 // someone's interrupted work: finish started things first
				}
				return 3
			}
			best := 99
			for i := range st.items {
				it := &st.items[i]
				if !it.Ready || !assigneeMatches(it.Assignee, me) {
					continue
				}
				if k := rank(it); k < best {
					best, pick = k, it
				}
			}
		}
	}
	if pick == nil {
		c := resp.Counts
		switch {
		case c.Total > 0 && c.Done+c.Skipped == c.Total:
			resp.Status = store.ContinuityDone
			resp.Hint = "Every item is done."
		case c.Total == 0:
			resp.Status = "stalled"
			resp.Hint = "The queue is empty. Add items with `claude-bus continuity add " + id + " \"<title>\"`."
		case c.InProgress > 0 || c.Ready > 0:
			resp.Status = "waiting"
			resp.Hint = fmt.Sprintf("Nothing is ready for you yet (%s). Wait with `claude-bus continuity next %s --wait 9m`.", c, id)
		default:
			resp.Status = "stalled"
			resp.Hint = fmt.Sprintf("Remaining items are blocked, failed or wait on those (%s). Tell the user; a blocked item needs their answer, a failed one a retry or a new plan.", c)
		}
		return resp, settle()
	}

	now := s.now()
	if !resumed {
		pick.Status, pick.Owner, pick.OwnerLabel = store.ItemInProgress, r.Session, s.who(ctx, r.Session)
		pick.Attempts++
		if pick.StartedAt == nil {
			pick.StartedAt = &now
		}
		pick.FinishedAt = nil
		pick.ProgressAt = &now // the progress clock starts at the claim
		pick.UpdatedAt = now
		if err := s.st.PutItem(ctx, *pick); err != nil {
			return resp, err
		}
		s.contLogLocked(ctx, id, pick.ID, r.Session, "claimed", "")
		verb := "started"
		if pick.Attempts > 1 {
			verb = "picked up"
		}
		s.contEventLocked(ctx, st.c, "item.claimed", pick.ID, r.Session, fmt.Sprintf("%s %s %s %q", pick.OwnerLabel, verb, pick.ID, pick.Title), nil)
		if err := s.contSettleLocked(ctx, st, r.Session); err != nil {
			return resp, err
		}
		resp.Status = "claimed"
	} else {
		resp.Status = "resumed"
		if err := settle(); err != nil {
			return resp, err
		}
	}
	cp := *st.item(pick.ID)
	resp.Item = &cp
	resp.Counts = countItems(st.items)
	for _, d := range cp.Deps {
		if dep := st.item(d); dep != nil {
			resp.Inputs = append(resp.Inputs, DepResult{ID: dep.ID, Title: dep.Title, Status: dep.Status, By: dep.OwnerLabel, Result: dep.Result})
		}
	}
	if cp.Attempts > 1 || resumed {
		resp.Log, _ = s.st.ContinuityLogTail(ctx, id, cp.ID, 30)
	}
	return resp, nil
}

func unmetDeps(st *contState, it *store.ContinuityItem) []string {
	out := []string{}
	for _, d := range it.Deps {
		if dep := st.item(d); dep != nil && !terminal(dep.Status) {
			out = append(out, d+" ("+dep.Status+")")
		}
	}
	return out
}

// ContinuityProgress records progress on an item the session holds. A pending
// item is claimed implicitly, which lets a session whose claim lapsed carry on.
func (s *Service) ContinuityProgress(ctx context.Context, id, itemID, session, text string, pct int) (store.ContinuityItem, error) {
	text = strings.TrimSpace(text)
	if session == "" {
		return store.ContinuityItem{}, invalid("session required")
	}
	if text == "" {
		return store.ContinuityItem{}, invalid("progress text required")
	}
	if len(text) > maxItemText {
		return store.ContinuityItem{}, invalid("text too long (max 16KiB)")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return store.ContinuityItem{}, err
	}
	it := st.item(itemID)
	if it == nil {
		return store.ContinuityItem{}, fmt.Errorf("%w: continuity %s has no item %q", ErrNotFound, id, itemID)
	}
	if err := s.takeLocked(ctx, st, it, session); err != nil {
		return store.ContinuityItem{}, err
	}
	now := s.now()
	it.Progress, it.ProgressAt, it.UpdatedAt = text, &now, now
	if pct > 0 {
		if pct > 100 {
			pct = 100
		}
		it.Pct = pct
	}
	if err := s.st.PutItem(ctx, *it); err != nil {
		return store.ContinuityItem{}, err
	}
	_, _ = s.st.Touch(ctx, session, "", now)
	s.contLogLocked(ctx, id, it.ID, session, "progress", text)
	body := fmt.Sprintf("%s on %s %q: %s", it.OwnerLabel, it.ID, it.Title, oneLine(text, 300))
	if it.Pct > 0 {
		body += fmt.Sprintf(" (%d%%)", it.Pct)
	}
	s.contEventLocked(ctx, st.c, "item.progress", it.ID, session, body, nil)
	if err := s.contSettleLocked(ctx, st, session); err != nil {
		return store.ContinuityItem{}, err
	}
	return *st.item(itemID), nil
}

// takeLocked makes session the holder of it, or explains why it can't be.
func (s *Service) takeLocked(ctx context.Context, st *contState, it *store.ContinuityItem, session string) error {
	switch {
	case it.Status == store.ItemInProgress && it.Owner == session:
		return nil
	case it.Status == store.ItemInProgress && isHuman(session):
		return nil // the user may act on anyone's item
	case it.Status == store.ItemInProgress:
		return fmt.Errorf("%w: item %s is held by %s; stop working on it and ask for other work with `claude-bus continuity next %s`", ErrConflict, it.ID, it.OwnerLabel, st.c.ID)
	case it.Status == store.ItemPending:
		now := s.now()
		it.Status, it.Owner, it.OwnerLabel = store.ItemInProgress, session, s.who(ctx, session)
		it.Attempts++
		if it.StartedAt == nil {
			it.StartedAt = &now
		}
		it.ProgressAt = &now
		s.contLogLocked(ctx, st.c.ID, it.ID, session, "claimed", "")
		return nil
	}
	return invalid("item %s is already %s", it.ID, it.Status)
}

// ContinuityFinish closes the session's work on an item. outcome is done,
// failed, blocked (needs the user), released (back to the queue with a
// checkpoint note) or skipped.
func (s *Service) ContinuityFinish(ctx context.Context, id, itemID, session, outcome, text string) (store.ContinuityItem, ContinuityCounts, error) {
	var none ContinuityCounts
	text = strings.TrimSpace(text)
	if session == "" {
		return store.ContinuityItem{}, none, invalid("session required")
	}
	if len(text) > maxItemText {
		return store.ContinuityItem{}, none, invalid("text too long (max 16KiB)")
	}
	switch outcome {
	case "done", "failed", "blocked", "released", "skipped":
	default:
		return store.ContinuityItem{}, none, invalid("bad outcome %q (done, failed, blocked, released or skipped)", outcome)
	}
	if (outcome == "failed" || outcome == "blocked") && text == "" {
		return store.ContinuityItem{}, none, invalid("say why the item is %s", outcome)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.contLoadLocked(ctx, id)
	if err != nil {
		return store.ContinuityItem{}, none, err
	}
	it := st.item(itemID)
	if it == nil {
		return store.ContinuityItem{}, none, fmt.Errorf("%w: continuity %s has no item %q", ErrNotFound, id, itemID)
	}
	if outcome == "released" && it.Status == store.ItemPending {
		return *it, countItems(st.items), nil
	}
	if it.Status == outcome {
		return *it, countItems(st.items), nil // idempotent
	}
	if outcome == "skipped" || outcome == "blocked" {
		// Plan decisions: allowed on items nobody holds.
		if it.Status == store.ItemInProgress && it.Owner != session && !isHuman(session) {
			return store.ContinuityItem{}, none, fmt.Errorf("%w: item %s is held by %s", ErrConflict, it.ID, it.OwnerLabel)
		}
	} else if err := s.takeLocked(ctx, st, it, session); err != nil {
		return store.ContinuityItem{}, none, err
	}
	now := s.now()
	who := s.who(ctx, session)
	it.UpdatedAt = now
	var body string
	var to []string
	switch outcome {
	case "done":
		it.Status, it.Result, it.Pct, it.FinishedAt = store.ItemDone, text, 100, &now
		body = fmt.Sprintf("%s finished %s %q", who, it.ID, it.Title)
		if text != "" {
			body += ": " + oneLine(text, 300)
		}
	case "skipped":
		it.Status, it.Result, it.FinishedAt = store.ItemSkipped, text, &now
		body = fmt.Sprintf("%s skipped %s %q", who, it.ID, it.Title)
		if text != "" {
			body += ": " + oneLine(text, 300)
		}
	case "failed":
		it.Status, it.Result, it.FinishedAt = store.ItemFailed, text, &now
		body = fmt.Sprintf("%s FAILED %s %q: %s", who, it.ID, it.Title, oneLine(text, 300))
		to = s.memberIDsLocked(ctx, id, session)
	case "blocked":
		it.Status, it.Result = store.ItemBlocked, text
		body = fmt.Sprintf("%s BLOCKED %s %q, needs the user: %s", who, it.ID, it.Title, oneLine(text, 300))
	case "released":
		it.Status = store.ItemPending
		if text != "" {
			it.Progress, it.ProgressAt = text, &now
		}
		body = fmt.Sprintf("%s released %s %q back to the queue", who, it.ID, it.Title)
		if text != "" {
			body += ": " + oneLine(text, 300)
		}
	}
	if err := s.st.PutItem(ctx, *it); err != nil {
		return store.ContinuityItem{}, none, err
	}
	_, _ = s.st.Touch(ctx, session, "", now)
	s.contLogLocked(ctx, id, it.ID, session, outcome, text)
	deriveItems(st.items)
	body += " — " + countItems(st.items).String()
	s.contEventLocked(ctx, st.c, "item."+outcome, it.ID, session, body, to)
	if err := s.contSettleLocked(ctx, st, session); err != nil {
		return store.ContinuityItem{}, none, err
	}
	return *st.item(itemID), countItems(st.items), nil
}

// ---------- per-session view (hooks, digest) ----------

// ContinuityMine is one continuity as seen by one session.
type ContinuityMine struct {
	ID      string           `json:"id"`
	Title   string           `json:"title"`
	Channel string           `json:"channel"`
	Status  string           `json:"status"`
	Rev     int64            `json:"rev"`
	Member  bool             `json:"member"`
	Hold    bool             `json:"hold"`
	Counts  ContinuityCounts `json:"counts"`
	// Held are the items the session holds; Interrupted are queued items it
	// worked on before.
	Held        []store.ContinuityItem `json:"held"`
	Interrupted []string               `json:"interrupted,omitempty"`
	// Ready lists the items the session could claim now; Working counts items
	// in progress in other sessions.
	Ready   []string `json:"ready"`
	Working int      `json:"working"`
	// Token changes whenever the session's situation changes. The Stop hook
	// holds a session at most once per token, so a session that can't make
	// headway is never trapped.
	Token string `json:"token"`
}

// ContinuityMineFor returns the open continuities a session is a member of,
// plus those on its channels it could join.
func (s *Service) ContinuityMineFor(ctx context.Context, session string) ([]ContinuityMine, error) {
	if session == "" {
		return nil, invalid("session required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	me := s.meLocked(ctx, session)
	ms, err := s.st.Memberships(ctx, session)
	if err != nil {
		return nil, err
	}
	member := map[string]store.ContinuityMember{}
	for _, m := range ms {
		member[m.Continuity] = m
	}
	onChannel := map[string]bool{}
	chs, _ := s.st.SessionChannels(ctx, session)
	for _, c := range chs {
		onChannel[c] = true
	}
	cs, err := s.st.ListContinuities(ctx, "")
	if err != nil {
		return nil, err
	}
	out := []ContinuityMine{}
	for _, c := range cs {
		m, isMember := member[c.ID]
		if c.Status != store.ContinuityActive && c.Status != store.ContinuityPaused {
			continue
		}
		if !isMember && !onChannel[c.Channel] {
			continue
		}
		items, err := s.st.Items(ctx, c.ID)
		if err != nil {
			return nil, err
		}
		deriveItems(items)
		v := ContinuityMine{ID: c.ID, Title: c.Title, Channel: c.Channel, Status: c.Status, Rev: c.Rev, Member: isMember, Hold: isMember && m.Hold,
			Counts: countItems(items), Held: []store.ContinuityItem{}, Ready: []string{}}
		for _, it := range items {
			switch {
			case it.Status == store.ItemInProgress && it.Owner == session:
				v.Held = append(v.Held, it)
			case it.Status == store.ItemInProgress:
				v.Working++
			case it.Ready && assigneeMatches(it.Assignee, me):
				v.Ready = append(v.Ready, it.ID)
				if it.Owner == session {
					v.Interrupted = append(v.Interrupted, it.ID)
				}
			}
		}
		switch {
		case len(v.Held) > 0:
			parts := []string{}
			for _, it := range v.Held {
				parts = append(parts, fmt.Sprintf("%s@%d", it.ID, it.UpdatedAt.UnixMilli()))
			}
			v.Token = "held:" + strings.Join(parts, ",")
		case len(v.Ready) > 0:
			v.Token = "ready:" + strings.Join(v.Ready, ",")
		case v.Working > 0:
			v.Token = fmt.Sprintf("wait:%d", c.Rev)
		}
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Member && !out[j].Member })
	return out, nil
}

// ---------- reaper ----------

// reapContinuityLocked returns items to the queue when their holder is gone:
// at once when the session ended, and after ContinuityOrphanGrace when it
// just went silent (a long tool call must not cost a session its item).
func (s *Service) reapContinuityLocked(ctx context.Context) {
	items, err := s.st.ItemsInProgress(ctx)
	if err != nil {
		s.log.Error("continuity items", "err", err)
		return
	}
	if len(items) == 0 {
		return
	}
	now := s.now()
	ttl, grace := s.Config().PresenceTTL.Duration, s.Config().ContinuityOrphanGrace.Duration
	touched := map[string]*contState{}
	for _, x := range items {
		why := ""
		sess, err := s.st.GetSession(ctx, x.Owner)
		known := err == nil
		switch {
		case known && sess.EndedAt == nil && now.Sub(sess.LastSeenAt) <= ttl:
			continue // live
		case known && sess.EndedAt != nil && sess.EndReason != "expired":
			why = "session " + x.OwnerLabel + " ended"
		default:
			last := x.UpdatedAt
			if known && sess.LastSeenAt.After(last) {
				last = sess.LastSeenAt
			}
			if now.Sub(last) <= grace {
				continue
			}
			why = fmt.Sprintf("session %s has been silent for %s", x.OwnerLabel, now.Sub(last).Round(time.Second))
		}
		st := touched[x.Continuity]
		if st == nil {
			if st, err = s.contLoadLocked(ctx, x.Continuity); err != nil {
				continue
			}
			touched[x.Continuity] = st
		}
		if it := st.item(x.ID); it != nil && it.Status == store.ItemInProgress {
			if err := s.requeueLocked(ctx, st, it, "", why); err != nil {
				s.log.Error("requeue item", "err", err)
			}
		}
	}
	for _, st := range touched {
		if err := s.contSettleLocked(ctx, st, ""); err != nil {
			s.log.Error("settle continuity", "err", err)
		}
	}
}

func oneLine(s string, max int) string {
	return truncate(strings.Join(strings.Fields(s), " "), max)
}
