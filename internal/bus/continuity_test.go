package bus

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/store"
)

func plan() []ItemSpec {
	return []ItemSpec{
		{ID: "schema", Title: "Design schema"},
		{ID: "api", Title: "Build API", Deps: []string{"schema"}},
		{ID: "ui", Title: "Build UI", Deps: []string{"schema"}},
		{ID: "e2e", Title: "End-to-end tests", Deps: []string{"api", "ui"}},
	}
}

func mustNext(t *testing.T, s *Service, id, session string) NextResponse {
	t.Helper()
	r, err := s.ContinuityNext(context.Background(), id, NextRequest{Session: session})
	if err != nil {
		t.Fatalf("next %s: %v", session, err)
	}
	return r
}

func finish(t *testing.T, s *Service, id, item, session, outcome, text string) {
	t.Helper()
	if _, _, err := s.ContinuityFinish(context.Background(), id, item, session, outcome, text); err != nil {
		t.Fatalf("%s %s by %s: %v", outcome, item, session, err)
	}
}

// The queue hands out items in dependency order, lets independent items run
// in parallel in different sessions, and closes itself when all are done.
func TestContinuityQueueOrderAndParallelism(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "global", "proj:x")
	reg(t, s, "B", "global", "proj:x")
	v, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "run", Title: "Big task", Session: "A", Items: plan()})
	if err != nil {
		t.Fatal(err)
	}
	if v.Channel != "proj:x" || v.Counts.Total != 4 || v.Counts.Ready != 1 || len(v.Members) != 1 {
		t.Fatalf("created %+v members %d", v.Counts, len(v.Members))
	}
	waves := map[string]int{}
	for _, it := range v.Items {
		waves[it.ID] = it.Wave
	}
	if waves["schema"] != 0 || waves["api"] != 1 || waves["ui"] != 1 || waves["e2e"] != 2 {
		t.Fatalf("waves %v", waves)
	}

	a := mustNext(t, s, "run", "A")
	if a.Status != "claimed" || a.Item.ID != "schema" {
		t.Fatalf("A first: %+v", a)
	}
	// Asking again returns the same item instead of a second one.
	if again := mustNext(t, s, "run", "A"); again.Status != "resumed" || again.Item.ID != "schema" {
		t.Fatalf("A again: %s %v", again.Status, again.Item)
	}
	// B has nothing yet: everything else waits for schema.
	if b := mustNext(t, s, "run", "B"); b.Status != "waiting" || b.Item != nil || len(b.Others) != 1 {
		t.Fatalf("B early: %+v", b)
	}
	// Someone else's item can't be reported on.
	if _, err := s.ContinuityProgress(ctx, "run", "schema", "B", "mine now", 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("progress on foreign item: %v", err)
	}
	if _, err := s.ContinuityProgress(ctx, "run", "schema", "A", "tables drafted", 50); err != nil {
		t.Fatal(err)
	}
	finish(t, s, "run", "schema", "A", "done", "tables: users, sessions")

	// Now api and ui are both ready: one each.
	a = mustNext(t, s, "run", "A")
	b := mustNext(t, s, "run", "B")
	if a.Item == nil || b.Item == nil || a.Item.ID == b.Item.ID || a.Item.Wave != 1 || b.Item.Wave != 1 {
		t.Fatalf("parallel wave: %v %v", a.Item, b.Item)
	}
	if len(a.Inputs) != 1 || a.Inputs[0].Result != "tables: users, sessions" {
		t.Fatalf("inputs %+v", a.Inputs)
	}
	finish(t, s, "run", a.Item.ID, "A", "done", "")
	if w := mustNext(t, s, "run", "A"); w.Status != "waiting" {
		t.Fatalf("A waits for B: %s", w.Status)
	}
	finish(t, s, "run", b.Item.ID, "B", "done", "")
	last := mustNext(t, s, "run", "B")
	if last.Item == nil || last.Item.ID != "e2e" {
		t.Fatalf("last: %+v", last)
	}
	finish(t, s, "run", "e2e", "B", "done", "green")
	v, _ = s.ContinuityGet(ctx, "run", 100)
	if v.Status != store.ContinuityDone || v.Counts.Done != 4 {
		t.Fatalf("end state %s %+v", v.Status, v.Counts)
	}
	if r := mustNext(t, s, "run", "A"); r.Status != "done" {
		t.Fatalf("after all: %s", r.Status)
	}
	kinds := map[string]int{}
	for _, l := range v.Log {
		kinds[l.Kind]++
	}
	if kinds["claimed"] != 4 || kinds["done"] != 4 || kinds["progress"] != 1 || kinds["completed"] != 1 {
		t.Fatalf("log kinds %v", kinds)
	}
	// Work added later reopens it.
	if _, err := s.ContinuityAdd(ctx, "run", "A", []ItemSpec{{Title: "Write docs", Deps: []string{"e2e"}}}); err != nil {
		t.Fatal(err)
	}
	if v, _ = s.ContinuityGet(ctx, "run", 0); v.Status != store.ContinuityActive || v.Counts.Ready != 1 {
		t.Fatalf("reopened: %s %+v", v.Status, v.Counts)
	}
}

func TestContinuityPlanValidation(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "global")
	bad := [][]ItemSpec{
		{{ID: "a", Title: "x", Deps: []string{"nope"}}},
		{{ID: "a", Title: "x", Deps: []string{"b"}}, {ID: "b", Title: "y", Deps: []string{"a"}}},
		{{ID: "a", Title: "x"}, {ID: "a", Title: "y"}},
		{{ID: "a", Title: ""}},
		{{ID: "bad id", Title: "x"}},
	}
	for i, items := range bad {
		if _, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "v", Title: "t", Session: "A", Items: items}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("plan %d: %v", i, err)
		}
	}
	// Nothing was left behind by the rejected plans; ids are derived from titles.
	v, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{Title: "Migrate Auth to OIDC!", Session: "A", Items: []ItemSpec{{Title: "one"}, {Title: "two"}}})
	if err != nil || v.ID != "migrate-auth-to-oidc" || v.Items[0].ID != "i1" || v.Items[1].ID != "i2" || v.Channel != "global" {
		t.Fatalf("derived: %v %+v", err, v)
	}
	v2, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{Title: "Migrate Auth to OIDC", Session: "A"})
	if err != nil || v2.ID != "migrate-auth-to-oidc-2" {
		t.Fatalf("second: %v %s", err, v2.ID)
	}
	// An edit can't introduce a cycle either.
	deps := []string{"i2"}
	if _, err := s.ContinuityEdit(ctx, v.ID, "i1", ItemPatch{Session: "A", Deps: &deps}); err != nil {
		t.Fatal(err)
	}
	deps = []string{"i1"}
	if _, err := s.ContinuityEdit(ctx, v.ID, "i2", ItemPatch{Session: "A", Deps: &deps}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("cycle by edit: %v", err)
	}
}

// Pause stops new claims, lets holders checkpoint, and resume hands the
// interrupted item back to whoever worked on it, with its history.
func TestContinuityPauseResumeAndCheckpoint(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "global", "proj:x")
	reg(t, s, "B", "global", "proj:x")
	if _, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "run", Title: "t", Session: "A",
		Items: []ItemSpec{{ID: "one", Title: "one"}, {ID: "two", Title: "two"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ContinuityJoin(ctx, "run", "B", true); err != nil {
		t.Fatal(err)
	}
	mustNext(t, s, "run", "A") // one
	mustNext(t, s, "run", "B") // two
	_, _ = s.Read(ctx, ReadRequest{Session: "B"})
	if _, err := s.ContinuitySetStatus(ctx, "run", "A", store.ContinuityPaused, "lunch"); err != nil {
		t.Fatal(err)
	}
	// The pause reaches B through the attention path.
	attn, _ := s.Read(ctx, ReadRequest{Session: "B", Attention: true})
	if len(attn) != 1 || !strings.Contains(attn[0].Body, "PAUSED") {
		t.Fatalf("pause attention: %v", bodies(attn, ""))
	}
	if r := mustNext(t, s, "run", "B"); r.Status != store.ContinuityPaused {
		t.Fatalf("next while paused: %s", r.Status)
	}
	finish(t, s, "run", "two", "B", "released", "half done: parser written, tests missing")
	finish(t, s, "run", "one", "A", "released", "")
	v, _ := s.ContinuityGet(ctx, "run", 0)
	if v.Counts.InProgress != 0 || v.Counts.Ready != 2 || v.Status != store.ContinuityPaused {
		t.Fatalf("paused state %s %+v", v.Status, v.Counts)
	}
	if _, err := s.ContinuitySetStatus(ctx, "run", "A", store.ContinuityActive, ""); err != nil {
		t.Fatal(err)
	}
	// B gets its own interrupted item back, not the first in line.
	r := mustNext(t, s, "run", "B")
	if r.Status != "claimed" || r.Item.ID != "two" || r.Item.Attempts != 2 || !strings.Contains(r.Item.Progress, "parser written") {
		t.Fatalf("resume B: %s %+v", r.Status, r.Item)
	}
	found := false
	for _, l := range r.Log {
		found = found || (l.Kind == "released" && strings.Contains(l.Text, "tests missing"))
	}
	if !found {
		t.Fatalf("history missing checkpoint: %+v", r.Log)
	}
}

func TestContinuityAssignment(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	if _, err := s.Register(ctx, RegisterRequest{ID: "A", Label: "lead", Project: "api", Channels: []string{"global", "group:plat"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Register(ctx, RegisterRequest{ID: "B", Label: "web", Project: "web", Channels: []string{"global", "group:plat"}}); err != nil {
		t.Fatal(err)
	}
	_, _ = s.Read(ctx, ReadRequest{Session: "B"})
	if _, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "run", Title: "t", Session: "A", Channel: "group:plat", Items: []ItemSpec{
		{ID: "front", Title: "frontend", Assignee: "@web"},
		{ID: "back", Title: "backend", Assignee: "proj:api"},
	}}); err != nil {
		t.Fatal(err)
	}
	// The assignee is told right away.
	attn, _ := s.Read(ctx, ReadRequest{Session: "B", Attention: true})
	if len(attn) != 1 || !strings.Contains(attn[0].Body, "front") {
		t.Fatalf("assignment attention: %v", bodies(attn, ""))
	}
	if r := mustNext(t, s, "run", "A"); r.Item == nil || r.Item.ID != "back" {
		t.Fatalf("A: %+v", r.Item)
	}
	finish(t, s, "run", "back", "A", "done", "")
	// front is ready but not A's to take.
	if r := mustNext(t, s, "run", "A"); r.Status != "waiting" {
		t.Fatalf("A must not take web's item: %s %v", r.Status, r.Item)
	}
	if r := mustNext(t, s, "run", "B"); r.Item == nil || r.Item.ID != "front" {
		t.Fatalf("B: %+v", r.Item)
	}
	// Blocked and failed items stall the queue instead of spinning it.
	finish(t, s, "run", "front", "B", "blocked", "which design system?")
	if r := mustNext(t, s, "run", "B"); r.Status != "stalled" {
		t.Fatalf("stalled: %s", r.Status)
	}
	mine, err := s.ContinuityMineFor(ctx, "B")
	if err != nil || len(mine) != 1 || mine[0].Token != "" || !mine[0].Member {
		t.Fatalf("mine after block: %v %+v", err, mine)
	}
}

// A waiting `next` wakes up when a dependency finishes.
func TestContinuityNextWaits(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "global")
	reg(t, s, "B", "global")
	if _, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "run", Title: "t", Session: "A",
		Items: []ItemSpec{{ID: "one", Title: "one"}, {ID: "two", Title: "two", Deps: []string{"one"}}}}); err != nil {
		t.Fatal(err)
	}
	mustNext(t, s, "run", "A")
	got := make(chan NextResponse, 1)
	go func() {
		r, _ := s.ContinuityNext(ctx, "run", NextRequest{Session: "B", WaitSeconds: 5})
		got <- r
	}()
	time.Sleep(100 * time.Millisecond)
	finish(t, s, "run", "one", "A", "done", "")
	select {
	case r := <-got:
		if r.Status != "claimed" || r.Item.ID != "two" {
			t.Fatalf("woke with %s %v", r.Status, r.Item)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("next --wait did not wake up")
	}
}

// Items of a session that ended go back to the queue at once; items of a
// session that only went silent stay with it for the grace period.
func TestContinuityReapsOrphans(t *testing.T) {
	s := newSvc(t, func(c *config.Daemon) {
		c.PresenceTTL.Duration = time.Minute
		c.ContinuityOrphanGrace.Duration = 10 * time.Minute
	})
	ctx := context.Background()
	now := time.Now().UTC()
	s.SetClock(func() time.Time { return now })
	reg(t, s, "A", "global")
	reg(t, s, "B", "global")
	if _, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "run", Title: "t", Session: "A",
		Items: []ItemSpec{{ID: "one", Title: "one"}, {ID: "two", Title: "two"}}}); err != nil {
		t.Fatal(err)
	}
	mustNext(t, s, "run", "A")
	mustNext(t, s, "run", "B")
	status := func() map[string]string {
		v, _ := s.ContinuityGet(ctx, "run", 0)
		m := map[string]string{}
		for _, it := range v.Items {
			m[it.ID] = it.Status
		}
		return m
	}
	// B ends explicitly, A goes silent past the presence TTL.
	if err := s.End(ctx, "B", "end:logout"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	s.Reap(ctx)
	if st := status(); st["one"] != store.ItemInProgress || st["two"] != store.ItemPending {
		t.Fatalf("after end: %v", st)
	}
	// A comes back within the grace period and still owns its item.
	reg(t, s, "A", "global")
	if _, err := s.ContinuityProgress(ctx, "run", "one", "A", "still here", 0); err != nil {
		t.Fatal(err)
	}
	now = now.Add(11 * time.Minute)
	s.Reap(ctx)
	if st := status(); st["one"] != store.ItemPending {
		t.Fatalf("after grace: %v", st)
	}
	// A new session picks up B's interrupted work first.
	reg(t, s, "C", "global")
	if r := mustNext(t, s, "run", "C"); r.Item == nil || r.Item.Attempts != 2 || len(r.Log) == 0 {
		t.Fatalf("C: %+v", r)
	}
}

// The Stop-hook token changes with the session's situation.
func TestContinuityMineToken(t *testing.T) {
	s := newSvc(t)
	ctx := context.Background()
	reg(t, s, "A", "global", "proj:x")
	reg(t, s, "B", "global", "proj:x")
	if _, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "run", Title: "t", Session: "A", Items: []ItemSpec{{ID: "one", Title: "one"}}}); err != nil {
		t.Fatal(err)
	}
	mine := func(id string) ContinuityMine {
		ms, err := s.ContinuityMineFor(ctx, id)
		if err != nil || len(ms) != 1 {
			t.Fatalf("mine %s: %v %+v", id, err, ms)
		}
		return ms[0]
	}
	if m := mine("A"); !m.Member || !m.Hold || m.Token != "ready:one" {
		t.Fatalf("A ready: %+v", m)
	}
	if m := mine("B"); m.Member || len(m.Ready) != 1 {
		t.Fatalf("B sees it without being a member: %+v", m)
	}
	mustNext(t, s, "run", "A")
	held := mine("A").Token
	if !strings.HasPrefix(held, "held:one@") {
		t.Fatalf("held token %q", held)
	}
	if _, err := s.ContinuityJoin(ctx, "run", "B", false); err != nil {
		t.Fatal(err)
	}
	if m := mine("B"); !m.Member || m.Hold || !strings.HasPrefix(m.Token, "wait:") {
		t.Fatalf("B waiting: %+v", m)
	}
	// A re-registration keeps the continuity's channel.
	if _, err := s.ContinuityCreate(ctx, ContinuityCreateRequest{ID: "other", Title: "t", Session: "A", Channel: "x:side"}); err != nil {
		t.Fatal(err)
	}
	reg(t, s, "A", "global", "proj:x")
	sess, _ := s.Session(ctx, "A")
	if !strings.Contains(strings.Join(sess.Channels, ","), "x:side") {
		t.Fatalf("channels after re-register: %v", sess.Channels)
	}
}
