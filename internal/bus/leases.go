package bus

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"time"

	"github.com/nseba/claude-bus/internal/store"
)

var resRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:\-/]{0,199}$`)

// AcquireRequest asks for a slot of a resource.
type AcquireRequest struct {
	Resource    string  `json:"resource"`
	Session     string  `json:"session"`
	TTLSeconds  float64 `json:"ttl_seconds,omitempty"`
	WaitSeconds float64 `json:"wait_seconds,omitempty"`
	Note        string  `json:"note,omitempty"`
	// Ticket continues waiting in a queue position obtained by an earlier call.
	Ticket string `json:"ticket,omitempty"`
}

// AcquireResponse is the outcome of Acquire.
type AcquireResponse struct {
	// Status: "granted", "queued" (still waiting; poll again with Ticket) or "busy" (no wait requested).
	Status   string       `json:"status"`
	Lease    *store.Lease `json:"lease,omitempty"`
	Ticket   string       `json:"ticket,omitempty"`
	Position int          `json:"position,omitempty"` // 1 = next in line
	Holders  []HolderInfo `json:"holders,omitempty"`
}

// HolderInfo describes a lease holder or waiter.
type HolderInfo struct {
	LeaseID   string    `json:"lease_id,omitempty"`
	Ticket    string    `json:"ticket,omitempty"`
	Session   string    `json:"session"`
	Label     string    `json:"label,omitempty"`
	Note      string    `json:"note,omitempty"`
	Since     time.Time `json:"since"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// ResourceStatus is the state of one resource.
type ResourceStatus struct {
	Name        string       `json:"name"`
	Capacity    int          `json:"capacity"`
	Description string       `json:"description,omitempty"`
	Holders     []HolderInfo `json:"holders"`
	Queue       []HolderInfo `json:"queue"`
}

// Capacity returns the configured capacity (default 1 = mutex).
func (s *Service) Capacity(resource string) int {
	if r, ok := s.Config().Resources[resource]; ok && r.Capacity > 0 {
		return r.Capacity
	}
	return 1
}

// Acquire takes a slot, waiting FIFO up to WaitSeconds. When the wait ends
// without a slot, Status is "queued" and the returned Ticket keeps the queue
// position for TicketGrace; pass it back to continue waiting.
func (s *Service) Acquire(ctx context.Context, r AcquireRequest) (AcquireResponse, error) {
	if !resRe.MatchString(r.Resource) {
		return AcquireResponse{}, invalid("bad resource name %q", r.Resource)
	}
	if r.Session == "" {
		return AcquireResponse{}, invalid("session required")
	}
	ttl := time.Duration(r.TTLSeconds * float64(time.Second))
	if ttl <= 0 {
		ttl = s.Config().DefaultLeaseTTL.Duration
	}
	if ttl < time.Second {
		ttl = time.Second
	}
	wait := time.Duration(r.WaitSeconds * float64(time.Second))
	if wait > 10*time.Minute {
		wait = 10 * time.Minute // long waits are done by re-polling with the ticket
	}

	s.mu.Lock()
	var w *waiter
	if r.Ticket != "" {
		w = s.tickets[r.Ticket]
		if w == nil || w.resource != r.Resource {
			s.mu.Unlock()
			return AcquireResponse{}, fmt.Errorf("%w: ticket %s unknown or expired", ErrNotFound, r.Ticket)
		}
	} else {
		rs := s.res(r.Resource)
		if len(rs.queue) == 0 && len(rs.leases) < s.Capacity(r.Resource) {
			l, err := s.grantOneLocked(ctx, r.Resource, r.Session, r.Note, ttl)
			s.mu.Unlock()
			if err != nil {
				return AcquireResponse{}, err
			}
			return AcquireResponse{Status: "granted", Lease: l}, nil
		}
		if wait <= 0 {
			holders := s.holdersLocked(ctx, r.Resource)
			s.mu.Unlock()
			return AcquireResponse{Status: "busy", Holders: holders}, nil
		}
		now := s.now()
		w = &waiter{
			ticket: newID(), resource: r.Resource, session: r.Session, note: r.Note, ttl: ttl,
			enqueued: now, lastPoll: now, done: make(chan struct{}),
		}
		rs.queue = append(rs.queue, w)
		s.tickets[w.ticket] = w
	}
	if resp, ok := s.collectLocked(w); ok {
		s.mu.Unlock()
		return resp, nil
	}
	w.polling++
	done := w.done
	s.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	case <-ctx.Done():
	case <-s.stop:
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	w.polling--
	w.lastPoll = s.now()
	if resp, ok := s.collectLocked(w); ok {
		if ctx.Err() != nil {
			// Client went away right as it was granted: keep the ticket so a
			// re-poll can still pick it up; the reaper frees it after the grace period.
			s.tickets[w.ticket] = w
		}
		return resp, nil
	}
	return AcquireResponse{Status: "queued", Ticket: w.ticket, Position: s.positionLocked(w), Holders: s.holdersLocked(ctx, w.resource)}, nil
}

// collectLocked returns the granted lease for w and forgets the ticket.
func (s *Service) collectLocked(w *waiter) (AcquireResponse, bool) {
	if w.lease == nil {
		return AcquireResponse{}, false
	}
	delete(s.tickets, w.ticket)
	return AcquireResponse{Status: "granted", Lease: w.lease, Ticket: w.ticket}, true
}

func (s *Service) positionLocked(w *waiter) int {
	for i, x := range s.res(w.resource).queue {
		if x == w {
			return i + 1
		}
	}
	return 0
}

func (s *Service) grantOneLocked(ctx context.Context, resource, session, note string, ttl time.Duration) (*store.Lease, error) {
	now := s.now()
	l := &store.Lease{ID: newID(), Resource: resource, SessionID: session, Note: note, TTL: ttl, AcquiredAt: now, ExpiresAt: now.Add(ttl)}
	if err := s.st.InsertLease(ctx, *l); err != nil {
		return nil, err
	}
	s.res(resource).leases[l.ID] = l
	body := fmt.Sprintf("lease %s acquired by %s", resource, s.who(ctx, session))
	if note != "" {
		body += ": " + truncate(note, 80)
	}
	s.eventLocked(ctx, resourceChannel(resource), body, map[string]any{"event": "lease.acquired", "resource": resource, "lease": l.ID, "session": session})
	return l, nil
}

// grantLocked hands free slots to the head of the queue.
func (s *Service) grantLocked(ctx context.Context, resource string) {
	rs := s.res(resource)
	capacity := s.Capacity(resource)
	for len(rs.queue) > 0 && len(rs.leases) < capacity {
		w := rs.queue[0]
		rs.queue = rs.queue[1:]
		l, err := s.grantOneLocked(ctx, resource, w.session, w.note, w.ttl)
		if err != nil {
			s.log.Error("grant lease", "resource", resource, "err", err)
			rs.queue = append([]*waiter{w}, rs.queue...)
			return
		}
		w.lease = l
		w.lastPoll = s.now() // grace for pick-up starts now
		close(w.done)
	}
}

// Release frees a lease.
func (s *Service) Release(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.findLeaseLocked(id)
	if l == nil {
		return fmt.Errorf("%w: lease %s (expired or already released)", ErrNotFound, id)
	}
	return s.releaseLocked(ctx, l, "released")
}

// Renew extends a lease by its TTL (or ttlSeconds when > 0).
func (s *Service) Renew(ctx context.Context, id string, ttlSeconds float64) (*store.Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.findLeaseLocked(id)
	if l == nil {
		return nil, fmt.Errorf("%w: lease %s (expired or already released)", ErrNotFound, id)
	}
	if ttlSeconds > 0 {
		l.TTL = time.Duration(ttlSeconds * float64(time.Second))
	}
	exp := s.now().Add(l.TTL)
	if err := s.st.UpdateLeaseExpiry(ctx, id, exp); err != nil {
		return nil, err
	}
	l.ExpiresAt = exp
	_, _ = s.st.Touch(ctx, l.SessionID, "", s.now())
	cp := *l
	return &cp, nil
}

func (s *Service) findLeaseLocked(id string) *store.Lease {
	for _, rs := range s.resources {
		if l, ok := rs.leases[id]; ok {
			return l
		}
	}
	return nil
}

func (s *Service) releaseLocked(ctx context.Context, l *store.Lease, why string) error {
	if err := s.st.DeleteLease(ctx, l.ID); err != nil {
		return err
	}
	delete(s.res(l.Resource).leases, l.ID)
	verb := "released"
	if why == "expired" {
		verb = "expired"
	}
	body := fmt.Sprintf("lease %s %s by %s", l.Resource, verb, s.who(ctx, l.SessionID))
	if why != "released" && why != "expired" {
		body = fmt.Sprintf("lease %s released (%s %s)", l.Resource, s.who(ctx, l.SessionID), why)
	}
	s.eventLocked(ctx, resourceChannel(l.Resource), body, map[string]any{"event": "lease." + verb, "resource": l.Resource, "lease": l.ID, "session": l.SessionID, "reason": why})
	s.grantLocked(ctx, l.Resource)
	return nil
}

// releaseSessionLocked drops all leases and queue positions of a session.
func (s *Service) releaseSessionLocked(ctx context.Context, session, reason string) {
	for name, rs := range s.resources {
		kept := rs.queue[:0]
		for _, w := range rs.queue {
			if w.session == session {
				delete(s.tickets, w.ticket)
				continue
			}
			kept = append(kept, w)
		}
		rs.queue = kept
		var mine []*store.Lease
		for _, l := range rs.leases {
			if l.SessionID == session {
				mine = append(mine, l)
			}
		}
		for _, l := range mine {
			if err := s.releaseLocked(ctx, l, "session "+reason); err != nil {
				s.log.Error("release on session end", "err", err)
			}
		}
		s.grantLocked(ctx, name)
	}
}

func (s *Service) holdersLocked(ctx context.Context, resource string) []HolderInfo {
	rs := s.res(resource)
	out := []HolderInfo{}
	for _, l := range rs.leases {
		out = append(out, HolderInfo{LeaseID: l.ID, Session: l.SessionID, Label: s.who(ctx, l.SessionID), Note: l.Note, Since: l.AcquiredAt, ExpiresAt: l.ExpiresAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

// Status returns the state of one resource, or of all known/declared resources when name is "".
func (s *Service) Status(ctx context.Context, name string) ([]ResourceStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := map[string]bool{}
	if name != "" {
		if !resRe.MatchString(name) {
			return nil, invalid("bad resource name %q", name)
		}
		names[name] = true
	} else {
		for n := range s.Config().Resources {
			names[n] = true
		}
		for n, rs := range s.resources {
			if len(rs.leases) > 0 || len(rs.queue) > 0 {
				names[n] = true
			}
		}
	}
	out := []ResourceStatus{}
	for n := range names {
		rs := s.res(n)
		st := ResourceStatus{Name: n, Capacity: s.Capacity(n), Description: s.Config().Resources[n].Description,
			Holders: s.holdersLocked(ctx, n), Queue: []HolderInfo{}}
		for _, w := range rs.queue {
			st.Queue = append(st.Queue, HolderInfo{Ticket: w.ticket, Session: w.session, Label: s.who(ctx, w.session), Note: w.note, Since: w.enqueued})
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
