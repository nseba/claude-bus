package bus

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/store"
)

func newSvc(t *testing.T, mut ...func(*config.Daemon)) *Service {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "bus.db"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultDaemon()
	cfg.ReaperTick.Duration = 50 * time.Millisecond
	for _, m := range mut {
		m(&cfg)
	}
	s, err := New(st, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Stop(); st.Close() })
	return s
}

func reg(t *testing.T, s *Service, id string, chans ...string) {
	t.Helper()
	if _, err := s.Register(context.Background(), RegisterRequest{ID: id, Project: "x", Channels: chans}); err != nil {
		t.Fatal(err)
	}
}

func bodies(ms []store.Message, kind string) []string {
	var out []string
	for _, m := range ms {
		if kind == "" || m.Kind == kind {
			out = append(out, m.Body)
		}
	}
	return out
}

// Acceptance 1: A posts, B reads exactly once; peek does not advance.
func TestReadExactlyOnceAndPeek(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "global", "proj:x")
	reg(t, s, "B", "global", "proj:x")
	// drain join events
	if _, err := s.Read(ctx, ReadRequest{Session: "B"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Read(ctx, ReadRequest{Session: "B", Channels: []string{"proj:x"}, Peek: true})
	if got := bodies(p, "msg"); len(got) != 1 || got[0] != "hello" {
		t.Fatalf("peek: %v", got)
	}
	r1, _ := s.Read(ctx, ReadRequest{Session: "B", Channels: []string{"proj:x"}})
	if got := bodies(r1, "msg"); len(got) != 1 {
		t.Fatalf("read1: %v", got)
	}
	r2, _ := s.Read(ctx, ReadRequest{Session: "B", Channels: []string{"proj:x"}})
	if len(r2) != 0 {
		t.Fatalf("read2 should be empty: %v", bodies(r2, ""))
	}
	// A does not see its own message.
	ra, _ := s.Read(ctx, ReadRequest{Session: "A", Channels: []string{"proj:x"}})
	if got := bodies(ra, "msg"); len(got) != 0 {
		t.Fatalf("own message returned: %v", got)
	}
}

// Acceptance 2: wait returns promptly on post and times out cleanly.
func TestWait(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "proj:x")
	reg(t, s, "B", "proj:x")
	_, _ = s.Read(ctx, ReadRequest{Session: "B"})

	start := time.Now()
	got, err := s.Wait(ctx, ReadRequest{Session: "B", Channels: []string{"proj:x"}}, 200*time.Millisecond)
	if err != nil || len(got) != 0 {
		t.Fatalf("timeout wait: %v %v", got, err)
	}
	if d := time.Since(start); d < 190*time.Millisecond || d > 400*time.Millisecond {
		t.Fatalf("timeout took %v", d)
	}

	var posted time.Time
	go func() {
		time.Sleep(100 * time.Millisecond)
		posted = time.Now()
		_, _ = s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Body: "ping"})
	}()
	got, err = s.Wait(ctx, ReadRequest{Session: "B", Channels: []string{"proj:x"}}, 5*time.Second)
	if err != nil || len(got) != 1 {
		t.Fatalf("wait: %v %v", got, err)
	}
	if d := time.Since(posted); d > 100*time.Millisecond {
		t.Fatalf("wait returned %v after post", d)
	}
}

func TestLeaseFIFOAndCapacity(t *testing.T) {
	s := newSvc(t)
	s.Start()
	ctx := context.Background()
	var running, maxRunning int32
	var order []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < 5; i++ {
		id := string(rune('a' + i))
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := s.Acquire(ctx, AcquireRequest{Resource: "heavy", Session: id, WaitSeconds: 10})
			if err != nil || resp.Status != "granted" {
				t.Errorf("acquire %s: %v %+v", id, err, resp)
				return
			}
			mu.Lock()
			order = append(order, id)
			mu.Unlock()
			n := atomic.AddInt32(&running, 1)
			for {
				m := atomic.LoadInt32(&maxRunning)
				if n <= m || atomic.CompareAndSwapInt32(&maxRunning, m, n) {
					break
				}
			}
			time.Sleep(300 * time.Millisecond)
			atomic.AddInt32(&running, -1)
			_ = s.Release(ctx, resp.Lease.ID)
		}()
		time.Sleep(20 * time.Millisecond) // deterministic arrival order
	}
	wg.Wait()
	if maxRunning != 2 {
		t.Fatalf("max concurrent = %d, want 2", maxRunning)
	}
	if got := string([]byte{order[0][0], order[1][0], order[2][0], order[3][0], order[4][0]}); got != "abcde" {
		t.Fatalf("order %s, want abcde", got)
	}
	if d := time.Since(start); d > 1500*time.Millisecond {
		t.Fatalf("took %v", d)
	}
}

func TestLeaseTicketKeepsPosition(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	a, _ := s.Acquire(ctx, AcquireRequest{Resource: "lock/x", Session: "A"})
	if a.Status != "granted" {
		t.Fatal(a)
	}
	b, _ := s.Acquire(ctx, AcquireRequest{Resource: "lock/x", Session: "B", WaitSeconds: 0.05})
	if b.Status != "queued" || b.Position != 1 || b.Ticket == "" {
		t.Fatalf("b: %+v", b)
	}
	c, _ := s.Acquire(ctx, AcquireRequest{Resource: "lock/x", Session: "C", WaitSeconds: 0.05})
	if c.Position != 2 {
		t.Fatalf("c: %+v", c)
	}
	busy, _ := s.Acquire(ctx, AcquireRequest{Resource: "lock/x", Session: "D"})
	if busy.Status != "busy" {
		t.Fatalf("d: %+v", busy)
	}
	_ = s.Release(ctx, a.Lease.ID)
	// B was granted while not polling; it picks the lease up with its ticket.
	b2, err := s.Acquire(ctx, AcquireRequest{Resource: "lock/x", Session: "B", Ticket: b.Ticket, WaitSeconds: 1})
	if err != nil || b2.Status != "granted" {
		t.Fatalf("b2: %+v %v", b2, err)
	}
	c2, _ := s.Acquire(ctx, AcquireRequest{Resource: "lock/x", Session: "C", Ticket: c.Ticket, WaitSeconds: 0.05})
	if c2.Status != "queued" || c2.Position != 1 {
		t.Fatalf("c2: %+v", c2)
	}
}

func TestAbandonedTicketDropped(t *testing.T) {
	s := newSvc(t, func(c *config.Daemon) { c.TicketGrace.Duration = 100 * time.Millisecond })
	ctx := context.Background()
	a, _ := s.Acquire(ctx, AcquireRequest{Resource: "m", Session: "A"})
	b, _ := s.Acquire(ctx, AcquireRequest{Resource: "m", Session: "B", WaitSeconds: 0.01})
	time.Sleep(150 * time.Millisecond)
	s.Reap(ctx)
	st, _ := s.Status(ctx, "m")
	if len(st[0].Queue) != 0 {
		t.Fatalf("queue not cleaned: %+v", st[0].Queue)
	}
	if _, err := s.Acquire(ctx, AcquireRequest{Resource: "m", Session: "B", Ticket: b.Ticket}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	_ = s.Release(ctx, a.Lease.ID)
}

// Acceptance 4 (service level): an unrenewed lease is reclaimed and an event posted.
func TestLeaseExpiry(t *testing.T) {
	s := newSvc(t)
	s.Start()
	ctx := context.Background()
	reg(t, s, "W", "global")
	_, _ = s.Read(ctx, ReadRequest{Session: "W"})
	a, _ := s.Acquire(ctx, AcquireRequest{Resource: "heavy", Session: "dead", TTLSeconds: 1})
	if a.Status != "granted" {
		t.Fatal(a)
	}
	got, _ := s.Wait(ctx, ReadRequest{Session: "W", Channels: []string{"global"}}, time.Second)
	_ = got // acquired event
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		msgs, _ := s.Wait(ctx, ReadRequest{Session: "W", Channels: []string{"global"}}, 200*time.Millisecond)
		for _, m := range msgs {
			if m.Kind == "event" && isLeaseEvent(m) && contains(m.Body, "expired") {
				st, _ := s.Status(ctx, "heavy")
				if len(st[0].Holders) != 0 {
					t.Fatal("holder still present")
				}
				return
			}
		}
	}
	t.Fatal("no expiry event")
}

// Acceptance 5: presence expiry releases leases and posts an "expired" event.
func TestPresenceExpiry(t *testing.T) {
	s := newSvc(t, func(c *config.Daemon) { c.PresenceTTL.Duration = 300 * time.Millisecond })
	s.Start()
	ctx := context.Background()
	reg(t, s, "A", "global", "proj:x")
	reg(t, s, "B", "global", "proj:x")
	a, _ := s.Acquire(ctx, AcquireRequest{Resource: "heavy", Session: "A", TTLSeconds: 600})
	if a.Status != "granted" {
		t.Fatal(a)
	}
	_, _ = s.Read(ctx, ReadRequest{Session: "B"})
	// keep B alive, let A lapse
	stopHB := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopHB:
				return
			case <-time.After(100 * time.Millisecond):
				_ = s.Heartbeat(ctx, "B", "")
			}
		}
	}()
	defer close(stopHB)
	var sawExpired, sawRelease bool
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (!sawExpired || !sawRelease) {
		msgs, _ := s.Wait(ctx, ReadRequest{Session: "B"}, 200*time.Millisecond)
		for _, m := range msgs {
			if contains(m.Body, "expired") && !isLeaseEvent(m) {
				sawExpired = true
			}
			if isLeaseEvent(m) && contains(m.Body, "released") {
				sawRelease = true
			}
		}
	}
	if !sawExpired || !sawRelease {
		t.Fatalf("expired=%v release=%v", sawExpired, sawRelease)
	}
	st, _ := s.Status(ctx, "heavy")
	if len(st[0].Holders) != 0 {
		t.Fatal("lease not released")
	}
	who, _ := s.Who(ctx, "proj:x")
	if len(who) != 1 || who[0].ID != "B" {
		t.Fatalf("who: %+v", who)
	}
	// A heartbeat for a session the bus never saw is rejected so the client registers.
	if err := s.Heartbeat(ctx, "nobody", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("heartbeat for unknown session: %v", err)
	}
}

// Acceptance 6: optimistic concurrency.
func TestNoteConcurrency(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	zero := int64(0)
	n1, err := s.NoteSet(ctx, NoteSetRequest{Key: "proj:x/owner/src", Value: "A", Session: "A", IfVersion: &zero})
	if err != nil || n1.Version != 1 {
		t.Fatalf("create: %v %+v", err, n1)
	}
	if _, err := s.NoteSet(ctx, NoteSetRequest{Key: "proj:x/owner/src", Value: "B", Session: "B", IfVersion: &zero}); !errors.Is(err, ErrConflict) {
		t.Fatalf("create-only should conflict: %v", err)
	}
	v1 := int64(1)
	if _, err := s.NoteSet(ctx, NoteSetRequest{Key: "proj:x/owner/src", Value: "A2", Session: "A", IfVersion: &v1}); err != nil {
		t.Fatal(err)
	}
	_, err = s.NoteSet(ctx, NoteSetRequest{Key: "proj:x/owner/src", Value: "B", Session: "B", IfVersion: &v1})
	var ce *ConflictError
	if !errors.As(err, &ce) || ce.Current != 2 || !contains(err.Error(), "version 2") {
		t.Fatalf("stale set: %v", err)
	}
	if err := s.NoteDelete(ctx, "proj:x/owner/src", "B", &v1); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale delete: %v", err)
	}
	list, _ := s.NoteList(ctx, "proj:x/owner/", 0)
	if len(list) != 1 || list[0].Value != "A2" {
		t.Fatalf("list: %+v", list)
	}
	if _, err := s.NoteSet(ctx, NoteSetRequest{Key: "nochannel", Value: "x", Session: "A"}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("bad key: %v", err)
	}
}

func TestNoteTTL(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	if _, err := s.NoteSet(ctx, NoteSetRequest{Key: "proj:x/owner/a", Value: "soft", Session: "A", TTLSeconds: 0.1}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := s.NoteGet(ctx, "proj:x/owner/a"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired note visible: %v", err)
	}
	zero := int64(0)
	n, err := s.NoteSet(ctx, NoteSetRequest{Key: "proj:x/owner/a", Value: "new", Session: "B", IfVersion: &zero})
	if err != nil || n.Version != 2 {
		t.Fatalf("create after expiry: %v %+v", err, n)
	}
}

func TestSessionEndReleasesLeases(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "global")
	a, _ := s.Acquire(ctx, AcquireRequest{Resource: "heavy", Session: "A"})
	b, _ := s.Acquire(ctx, AcquireRequest{Resource: "heavy", Session: "A"})
	c, _ := s.Acquire(ctx, AcquireRequest{Resource: "heavy", Session: "B", WaitSeconds: 0.01})
	if a.Status != "granted" || b.Status != "granted" || c.Status != "queued" {
		t.Fatal(a, b, c)
	}
	if err := s.End(ctx, "A", "logout"); err != nil {
		t.Fatal(err)
	}
	c2, _ := s.Acquire(ctx, AcquireRequest{Resource: "heavy", Session: "B", Ticket: c.Ticket})
	if c2.Status != "granted" {
		t.Fatalf("B not granted after A ended: %+v", c2)
	}
}

func TestAttentionAndMentions(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	if _, err := s.Register(ctx, RegisterRequest{ID: "sess-bbbbbbbb", Label: "bob", Channels: []string{"proj:x"}}); err != nil {
		t.Fatal(err)
	}
	reg(t, s, "A", "proj:x")
	_, _ = s.Read(ctx, ReadRequest{Session: "sess-bbbbbbbb"})
	_, _ = s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Body: "fyi"})
	_, _ = s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Body: "hey @bob can you look"})
	_, _ = s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Body: "@bobby not you"})
	_, _ = s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Kind: "request", Body: "who owns db?"})
	att, _ := s.Read(ctx, ReadRequest{Session: "sess-bbbbbbbb", Attention: true})
	if got := bodies(att, ""); len(got) != 2 {
		t.Fatalf("attention: %v", got)
	}
	att2, _ := s.Read(ctx, ReadRequest{Session: "sess-bbbbbbbb", Attention: true})
	if len(att2) != 0 {
		t.Fatalf("attention repeated: %v", bodies(att2, ""))
	}
	all, _ := s.Read(ctx, ReadRequest{Session: "sess-bbbbbbbb"})
	if got := bodies(all, ""); len(got) != 2 || got[0] != "fyi" || got[1] != "@bobby not you" {
		t.Fatalf("main read should skip attention-delivered: %v", got)
	}
}

func TestJoinBacklog(t *testing.T) {
	s := newSvc(t, func(c *config.Daemon) { c.JoinBacklog.Duration = time.Hour })
	ctx := context.Background()
	old := time.Now().Add(-2 * time.Hour)
	s.SetClock(func() time.Time { return old })
	_, _ = s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Body: "ancient"})
	s.SetClock(func() time.Time { return time.Now().UTC() })
	_, _ = s.Post(ctx, PostRequest{Channel: "proj:x", Session: "A", Body: "recent"})
	got, _ := s.Read(ctx, ReadRequest{Session: "N", Channels: []string{"proj:x"}})
	if b := bodies(got, ""); len(b) != 1 || b[0] != "recent" {
		t.Fatalf("backlog: %v", b)
	}
}

func TestValidChannel(t *testing.T) {
	for _, c := range []string{"global", "proj:demo", "group:platform", "x:adhoc.1"} {
		if !ValidChannel(c) {
			t.Errorf("%s should be valid", c)
		}
	}
	for _, c := range []string{"", "foo", "proj:", "proj:/x", "global2", "proj:a b"} {
		if ValidChannel(c) {
			t.Errorf("%q should be invalid", c)
		}
	}
	if channelOf("proj:demo/lock/db") != "proj:demo" || resourceChannel("heavy") != "global" {
		t.Fatal("channelOf")
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})())
}

func TestSkipPresenceEvents(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "a", "global")
	reg(t, s, "b", "global") // posts "b joined"
	if _, err := s.Post(ctx, PostRequest{Channel: "global", Session: "b", Body: "real work"}); err != nil {
		t.Fatal(err)
	}
	ms, err := s.Read(ctx, ReadRequest{Session: "a", SkipPresenceEvents: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].Body != "real work" {
		t.Fatalf("got %+v", ms)
	}
}

// A heartbeat brings back a session that only expired, but not one that ended.
func TestHeartbeatRevivesExpired(t *testing.T) {
	s := newSvc(t, func(c *config.Daemon) { c.PresenceTTL.Duration = 50 * time.Millisecond })
	ctx := context.Background()
	if _, err := s.Register(ctx, RegisterRequest{ID: "A", Label: "a", Channels: []string{"proj:x"}}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(80 * time.Millisecond)
	s.Reap(ctx)
	if live, _ := s.Who(ctx, ""); len(live) != 0 {
		t.Fatalf("expected expiry, live: %+v", live)
	}
	if err := s.Heartbeat(ctx, "A", ""); err != nil {
		t.Fatalf("heartbeat after expiry: %v", err)
	}
	live, _ := s.Who(ctx, "proj:x")
	if len(live) != 1 || live[0].Label != "a" {
		t.Fatalf("not revived with its channel: %+v", live)
	}
	if err := s.End(ctx, "A", "clear"); err != nil {
		t.Fatal(err)
	}
	if err := s.Heartbeat(ctx, "A", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ended session must stay ended, got %v", err)
	}
}
