package manager

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"wacalls/internal/landline/sip"
)

type uaLog struct {
	mu   sync.Mutex
	cfgs []sip.Config
}

func (u *uaLog) newUA(cfg sip.Config) *sip.UA {
	u.mu.Lock()
	u.cfgs = append(u.cfgs, cfg)
	u.mu.Unlock()
	cfg.WSSURL = "ws://127.0.0.1:1/ws" // never reaches a PBX in unit tests
	return sip.NewUA(cfg)
}

func (u *uaLog) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.cfgs)
}

func settings() *Settings {
	return &Settings{WSSURL: "wss://pbx.example/ws", SIPDomain: "pbx.example"}
}

func line(id, agent, pass string) Line {
	return Line{ID: id, AgentID: agent, Extension: "ext" + id, AuthUsername: "ext" + id, Password: pass, CallerID: "0110000000",
		MaxCalls: 2, InboundEnabled: true, OutboundEnabled: true, Accepting: true}
}

func TestApplyLifecycle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	uas := &uaLog{}
	m := New(Config{NewUA: uas.newUA, Fetch: func(context.Context, FetchRequest) (Snapshot, error) { return Snapshot{}, nil }})

	m.Apply(ctx, Snapshot{Enabled: true, Settings: settings(), Lines: []Line{line("1", "agentA", "p1"), line("2", "agentB", "p2"),
		{ID: "3", Extension: "x", Password: "p", TestOnly: true, InboundEnabled: true}}})
	if uas.count() != 2 {
		t.Fatalf("started %d UAs, want 2 (test-only line must not run)", uas.count())
	}
	l, _, ua, err := m.ForAgent("agentA")
	if err != nil || l.ID != "1" || ua == nil || !l.Accepting {
		t.Fatalf("ForAgent: %+v %v", l, err)
	}
	if _, _, _, err := m.ForAgent("nobody"); err != ErrNoLine {
		t.Fatalf("unknown agent: %v", err)
	}

	// Non-credential change: updated in place, no reconnect.
	l1 := line("1", "agentA", "p1")
	l1.Accepting, l1.BlockedReason = false, "quota_blocked"
	m.Apply(ctx, Snapshot{Enabled: true, Settings: settings(), Lines: []Line{l1, line("2", "agentB", "p2")}})
	if uas.count() != 2 {
		t.Fatalf("accepting change reconnected the line (%d UAs)", uas.count())
	}
	if l, _, _, _ := m.ForAgent("agentA"); l.Accepting || l.BlockedReason != "quota_blocked" {
		t.Fatalf("accepting not updated: %+v", l)
	}

	// Password change: reconnect.
	m.Apply(ctx, Snapshot{Enabled: true, Settings: settings(), Lines: []Line{line("1", "agentA", "new"), line("2", "agentB", "p2")}})
	if uas.count() != 3 {
		t.Fatalf("password change must reconnect (UAs=%d)", uas.count())
	}

	// Line removed.
	m.Apply(ctx, Snapshot{Enabled: true, Settings: settings(), Lines: []Line{line("1", "agentA", "new")}})
	if _, _, _, err := m.ForAgent("agentB"); err != ErrNoLine {
		t.Fatal("removed line still served")
	}

	// Views never carry the password.
	_, _, views := m.Views()
	b, _ := json.Marshal(views)
	if strings.Contains(string(b), "new") || strings.Contains(string(b), "password") || len(views) != 1 {
		t.Fatalf("views leak or wrong: %s", b)
	}

	// Feature off: everything stops.
	m.Apply(ctx, Snapshot{Enabled: false, Settings: settings(), Lines: []Line{line("1", "agentA", "new")}})
	if _, _, v := m.Views(); len(v) != 0 {
		t.Fatalf("lines still running with landline disabled: %d", len(v))
	}
}

func TestStaleConfigStopsAccepting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	uas := &uaLog{}
	m := New(Config{NewUA: uas.newUA, StaleAfter: 30 * time.Millisecond})
	m.Apply(ctx, Snapshot{Enabled: true, Settings: settings(), Lines: []Line{line("1", "agentA", "p")}})
	if l, _, _, _ := m.ForAgent("agentA"); !l.Accepting {
		t.Fatal("fresh config should accept")
	}
	time.Sleep(50 * time.Millisecond)
	if l, _, _, _ := m.ForAgent("agentA"); l.Accepting || l.BlockedReason != "config_stale" {
		t.Fatalf("stale config must stop accepting: %+v", l)
	}
}

func TestRunStopsLinesOnShutdown(t *testing.T) {
	uas := &uaLog{}
	fetches := make(chan FetchRequest, 10)
	m := New(Config{NewUA: uas.newUA, Interval: time.Hour, Fetch: func(_ context.Context, r FetchRequest) (Snapshot, error) {
		fetches <- r
		return Snapshot{Enabled: true, Settings: settings(), Lines: []Line{line("1", "agentA", "p")}}, nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	<-fetches
	m.Reload()
	select {
	case r := <-fetches:
		if len(r.Status) != 1 || r.Status[0].ID != "1" {
			t.Fatalf("status not reported on refetch: %+v", r.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Reload did not refetch")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
	if _, _, v := m.Views(); len(v) != 0 {
		t.Fatal("lines left running after shutdown")
	}
}

func TestStringList(t *testing.T) {
	var s Settings
	if err := json.Unmarshal([]byte(`{"ice_servers":[{"urls":"stun:a"},{"urls":["stun:b","stun:c"]}]}`), &s); err != nil {
		t.Fatal(err)
	}
	if len(s.ICEServers) != 2 || s.ICEServers[0].URLs[0] != "stun:a" || len(s.ICEServers[1].URLs) != 2 {
		t.Fatalf("%+v", s.ICEServers)
	}
}
