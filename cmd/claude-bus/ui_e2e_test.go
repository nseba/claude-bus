package main

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/store"
)

func TestUIPageOpen(t *testing.T) {
	e := startBus(t)
	resp, err := http.Get(e.srv.URL + "/ui")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "<title>claude-bus</title>") {
		t.Fatalf("GET /ui: %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "connect-src 'self'") {
		t.Fatalf("csp %q", csp)
	}
	// The API behind it still needs the token.
	resp, err = http.Get(e.srv.URL + "/v1/overview")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("overview without token: %d", resp.StatusCode)
	}
}

func TestOverviewAndEvents(t *testing.T) {
	e := startBus(t)
	ctx := context.Background()
	for _, id := range []string{"s-one", "s-two"} {
		if _, err := e.cl.Register(ctx, bus.RegisterRequest{ID: id, Label: id, Project: "demo", Host: "box", Channels: []string{"global", "proj:demo"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.cl.Post(ctx, bus.PostRequest{Channel: "proj:demo", Session: "s-one", Body: "hello"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cl.Acquire(ctx, bus.AcquireRequest{Resource: "heavy", Session: "s-two"}); err != nil {
		t.Fatal(err)
	}
	if err := e.cl.End(ctx, "s-one", "test"); err != nil {
		t.Fatal(err)
	}

	var ov bus.Overview
	if err := e.cl.Do(ctx, http.MethodGet, "/v1/overview?history=1h", nil, &ov); err != nil {
		t.Fatal(err)
	}
	live := map[string]bool{}
	for _, s := range ov.Sessions {
		live[s.ID] = s.Live
	}
	if len(live) != 2 || live["s-one"] || !live["s-two"] {
		t.Fatalf("sessions %+v", live)
	}
	var demo *bus.ChannelView
	for i := range ov.Channels {
		if ov.Channels[i].Name == "proj:demo" {
			demo = &ov.Channels[i]
		}
	}
	if demo == nil || demo.Messages < 1 || len(demo.Members) != 1 || demo.Members[0] != "s-two" {
		t.Fatalf("proj:demo %+v", demo)
	}
	heavy := false
	for _, r := range ov.Resources {
		if r.Name == "heavy" && len(r.Holders) == 1 && r.Holders[0].Session == "s-two" {
			heavy = true
		}
	}
	if !heavy {
		t.Fatalf("resources %+v", ov.Resources)
	}
	if ov.LastSeq == 0 || len(ov.Recent) == 0 {
		t.Fatalf("recent empty")
	}
	found := false
	for _, m := range ov.Recent {
		if m.Body == "hello" && m.From == "s-one" {
			found = true
		}
	}
	if !found {
		t.Fatalf("hello not in recent")
	}

	// history=0s still lists live sessions but drops ended ones.
	var ov0 bus.Overview
	if err := e.cl.Do(ctx, http.MethodGet, "/v1/overview?history=0s", nil, &ov0); err != nil {
		t.Fatal(err)
	}
	if len(ov0.Sessions) != 1 || ov0.Sessions[0].ID != "s-two" {
		t.Fatalf("history=0s sessions %+v", ov0.Sessions)
	}

	// events long-polls across channels from last_seq.
	type evResp struct {
		Messages []store.Message `json:"messages"`
	}
	got := make(chan evResp, 1)
	go func() {
		var r evResp
		_ = e.cl.Do(ctx, http.MethodGet, "/v1/events?timeout=5&after="+strconv.FormatInt(ov.LastSeq, 10), nil, &r)
		got <- r
	}()
	time.Sleep(200 * time.Millisecond)
	if _, err := e.cl.Post(ctx, bus.PostRequest{Channel: "x:other", Session: "human:me", Kind: "request", Body: "ping"}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if len(r.Messages) != 1 || r.Messages[0].Body != "ping" || r.Messages[0].From != "human:me" || r.Messages[0].Channel != "x:other" {
			t.Fatalf("events %+v", r.Messages)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("events did not wake up")
	}
}
