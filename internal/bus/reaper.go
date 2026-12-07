package bus

import (
	"context"
	"fmt"
	"time"

	"github.com/nseba/claude-bus/internal/store"
)

// Start runs the background reaper until Stop is called.
func (s *Service) Start() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		tick := time.NewTicker(s.Config().ReaperTick.Duration)
		defer tick.Stop()
		lastPrune := time.Time{}
		for {
			select {
			case <-s.stop:
				return
			case <-tick.C:
				s.Reap(context.Background())
				if time.Since(lastPrune) > 10*time.Minute {
					s.Prune(context.Background())
					lastPrune = time.Now()
				}
			}
		}
	}()
}

// Stop stops background work and wakes all waiters.
func (s *Service) Stop() {
	s.stopOnce.Do(func() { close(s.stop) })
	s.wg.Wait()
}

// Reap expires leases, sessions, notes and abandoned queue tickets. Safe to call any time.
func (s *Service) Reap(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()

	// Leases past their expiry.
	for _, rs := range s.resources {
		var expired []*store.Lease
		for _, l := range rs.leases {
			if !now.Before(l.ExpiresAt) {
				expired = append(expired, l)
			}
		}
		for _, l := range expired {
			if err := s.releaseLocked(ctx, l, "expired"); err != nil {
				s.log.Error("expire lease", "err", err)
			}
		}
	}

	// Sessions whose presence lapsed.
	ids, err := s.st.StaleSessions(ctx, now.Add(-s.Config().PresenceTTL.Duration))
	if err != nil {
		s.log.Error("stale sessions", "err", err)
	}
	for _, id := range ids {
		if err := s.endLocked(ctx, id, "expired"); err != nil {
			s.log.Error("expire session", "id", id, "err", err)
		}
	}

	// Continuity items whose holder is gone go back to the queue.
	s.reapContinuityLocked(ctx)

	// Queue tickets nobody polls any more, and granted leases nobody picked up.
	grace := s.Config().TicketGrace.Duration
	for id, w := range s.tickets {
		if w.polling > 0 || now.Sub(w.lastPoll) < grace {
			continue
		}
		delete(s.tickets, id)
		if w.lease != nil {
			if l := s.findLeaseLocked(w.lease.ID); l != nil {
				_ = s.releaseLocked(ctx, l, "not collected")
			}
			continue
		}
		rs := s.res(w.resource)
		for i, x := range rs.queue {
			if x == w {
				rs.queue = append(rs.queue[:i], rs.queue[i+1:]...)
				break
			}
		}
		s.grantLocked(ctx, w.resource)
	}

	// Notes whose TTL ran out.
	notes, err := s.st.ExpiredNotes(ctx, now)
	if err != nil {
		s.log.Error("expired notes", "err", err)
	}
	for _, n := range notes {
		if err := s.st.DeleteNote(ctx, n.Key); err != nil {
			continue
		}
		s.eventLocked(ctx, n.Channel, fmt.Sprintf("note %s expired", n.Key), map[string]any{"event": "note.expired", "key": n.Key})
	}
}

// Prune applies message retention.
func (s *Service) Prune(ctx context.Context) {
	c := s.Config()
	if c.RetentionDays <= 0 && c.RetentionMessages <= 0 {
		return
	}
	cutoff := time.Time{}
	if c.RetentionDays > 0 {
		cutoff = s.now().Add(-time.Duration(c.RetentionDays) * 24 * time.Hour)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.st.PruneMessages(ctx, cutoff, c.RetentionMessages)
	if err != nil {
		s.log.Error("prune", "err", err)
	} else if n > 0 {
		s.log.Info("pruned messages", "count", n)
	}
}
