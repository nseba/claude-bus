package bus

import (
	"context"
	"time"

	"github.com/nseba/claude-bus/internal/store"
)

// SessionView is a session as shown by the web UI.
type SessionView struct {
	store.Session
	Live bool `json:"live"`
}

// ChannelView is a channel with its live members.
type ChannelView struct {
	store.ChannelStat
	Members []string `json:"members"` // live session ids
}

// Overview is a snapshot of the whole bus for the web UI.
type Overview struct {
	Now         time.Time        `json:"now"`
	PresenceTTL float64          `json:"presence_ttl_seconds"`
	Sessions    []SessionView    `json:"sessions"`
	Channels    []ChannelView    `json:"channels"`
	Resources   []ResourceStatus `json:"resources"`
	Notes       []store.Note     `json:"notes"`
	// Continuities holds every open continuity and those closed recently.
	Continuities []ContinuityView `json:"continuities"`
	Recent       []store.Message  `json:"recent"`
	LastSeq      int64            `json:"last_seq"`
}

// Overview returns everything the web UI renders. Sessions that ended or
// expired within `history` are included with Live=false.
func (s *Service) Overview(ctx context.Context, history time.Duration, recent int) (Overview, error) {
	now := s.now()
	ttl := s.Config().PresenceTTL.Duration
	o := Overview{Now: now, PresenceTTL: ttl.Seconds()}
	since := now.Add(-history)
	if ttlSince := now.Add(-ttl); ttlSince.Before(since) {
		since = ttlSince // always include every live session
	}
	ss, err := s.st.RecentSessions(ctx, since)
	if err != nil {
		return o, err
	}
	members := map[string][]string{}
	o.Sessions = []SessionView{}
	for _, x := range ss {
		live := x.EndedAt == nil && now.Sub(x.LastSeenAt) <= ttl
		if !live {
			gone := x.LastSeenAt
			if x.EndedAt != nil {
				gone = *x.EndedAt
			}
			if now.Sub(gone) > history {
				continue
			}
		}
		o.Sessions = append(o.Sessions, SessionView{Session: x, Live: live})
		if live {
			for _, c := range x.Channels {
				members[c] = append(members[c], x.ID)
			}
		}
	}
	stats, err := s.st.ChannelStats(ctx)
	if err != nil {
		return o, err
	}
	o.Channels = []ChannelView{}
	for _, c := range stats {
		m := members[c.Name]
		if m == nil {
			m = []string{}
		}
		o.Channels = append(o.Channels, ChannelView{ChannelStat: c, Members: m})
	}
	if o.Resources, err = s.Status(ctx, ""); err != nil {
		return o, err
	}
	if o.Notes, err = s.NoteList(ctx, "", 500); err != nil {
		return o, err
	}
	closedSince := now.Add(-max(history, 24*time.Hour))
	s.mu.Lock()
	o.Continuities, err = s.contListLocked(ctx, "", func(c store.Continuity) bool {
		return c.Status == store.ContinuityActive || c.Status == store.ContinuityPaused || c.UpdatedAt.After(closedSince)
	})
	s.mu.Unlock()
	if err != nil {
		return o, err
	}
	if len(o.Continuities) > 30 {
		o.Continuities = o.Continuities[:30]
	}
	if o.Recent, err = s.Events(ctx, -1, recent); err != nil {
		return o, err
	}
	if n := len(o.Recent); n > 0 {
		o.LastSeq = o.Recent[n-1].Seq
	}
	return o, nil
}

// Events returns messages on all channels after seq (after < 0: the newest
// limit messages), with sender labels.
func (s *Service) Events(ctx context.Context, after int64, limit int) ([]store.Message, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	ms, err := s.st.MessagesSince(ctx, after, limit)
	if err != nil {
		return nil, err
	}
	labels := map[string]string{SystemSession: SystemSession}
	for i := range ms {
		id := ms[i].SessionID
		if _, ok := labels[id]; !ok {
			labels[id] = s.who(ctx, id)
		}
		ms[i].From = labels[id]
	}
	return ms, nil
}

// WaitEvents long-polls for messages on any channel after seq.
func (s *Service) WaitEvents(ctx context.Context, after int64, timeout time.Duration) ([]store.Message, error) {
	if timeout > 5*time.Minute {
		timeout = 5 * time.Minute
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for {
		ch := s.waitCh()
		ms, err := s.Events(ctx, after, 500)
		if err != nil || len(ms) > 0 {
			return ms, err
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
