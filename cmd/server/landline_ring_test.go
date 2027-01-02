package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"wacalls/internal/landline/manager"
	"wacalls/internal/landline/sip"
)

// ringRig is one landline connected to a pretend phone exchange.
type ringRig struct {
	t      *testing.T
	ls     *landlineService
	pbx    *sip.Conn
	in     chan *sip.Message
	missed chan string
}

func newRingRig(t *testing.T, ring time.Duration) *ringRig {
	t.Setenv("GEMINI_API_KEY", "test") // never used: no call here gets as far as the voice
	r := &ringRig{t: t, in: make(chan *sip.Message, 32), missed: make(chan string, 8)}
	conns := make(chan *sip.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := websocket.Accept(w, req, &websocket.AcceptOptions{Subprotocols: []string{"sip"}})
		if err != nil {
			return
		}
		c := sip.NewConn(ws)
		conns <- c
		for {
			m, err := c.Read(context.Background())
			if err != nil {
				return
			}
			r.in <- m
		}
	}))
	t.Cleanup(srv.Close)

	ls := newLandlineService(&server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}, nil)
	ls.ringTime = func() time.Duration { return ring }
	ls.agentConfig = func(context.Context, string) (AgentConfigRow, error) {
		return AgentConfigRow{Platform: "global", VoiceEnabled: true}, nil
	}
	ls.emit = func(_, _, _, event string, data any) {
		if event == "call.missed" {
			r.missed <- data.(map[string]any)["reason"].(string)
		}
	}
	r.ls = ls
	line := manager.Line{ID: "line", AgentID: "agent", MaxCalls: 1, InboundEnabled: true, Accepting: true}
	ua := sip.NewUA(sip.Config{WSSURL: "ws" + strings.TrimPrefix(srv.URL, "http"), Domain: "pbx.test", Extension: "1001"})
	ua.OnInvite = func(c *sip.Call) { ls.onInbound(line, manager.Settings{}, c) }
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go ua.Run(ctx)
	r.pbx = <-conns
	return r
}

func (r *ringRig) send(method, callID string) {
	m := &sip.Message{Method: method, RequestURI: "sip:1001@abc.invalid;transport=ws"}
	m.Add("Via", "SIP/2.0/WSS 127.0.0.1:8089;branch="+sip.NewBranch())
	m.Add("From", "<sip:0771234567@pbx.test>;tag=caller")
	m.Add("To", "<sip:1001@pbx.test>")
	m.Add("Call-ID", callID)
	m.Add("CSeq", "1 "+method)
	m.Body = []byte("no audio in here")
	if err := r.pbx.Send(context.Background(), m); err != nil {
		r.t.Fatal(err)
	}
}

// expect waits for the next answer to one call and checks its code.
func (r *ringRig) expect(callID string, code int) {
	r.t.Helper()
	select {
	case m := <-r.in:
		if m.Get("Call-ID") != callID || m.StatusCode != code {
			r.t.Fatalf("want %d for %s, got %d for %s", code, callID, m.StatusCode, m.Get("Call-ID"))
		}
	case <-time.After(5 * time.Second):
		r.t.Fatalf("no %d for %s", code, callID)
	}
}

func (r *ringRig) expectMissed(reason string) {
	r.t.Helper()
	select {
	case got := <-r.missed:
		if got != reason {
			r.t.Fatalf("missed because %q, want %q", got, reason)
		}
	case <-time.After(5 * time.Second):
		r.t.Fatal("call not reported as missed")
	}
}

// free waits until the line can take a call again.
func (r *ringRig) free() {
	r.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if r.ls.cap.InUse("") == 0 && len(r.ls.activeCalls()) == 0 {
			return
		}
	}
	r.t.Fatal("line still taken")
}

func TestLandlineRingsBeforeAnswering(t *testing.T) {
	r := newRingRig(t, 400*time.Millisecond)
	start := time.Now()
	r.send("INVITE", "a")
	r.expect("a", 100)
	r.expect("a", 180)
	r.expect("a", 488) // the answering step: this call offers no audio, so it ends there
	if d := time.Since(start); d < 400*time.Millisecond {
		t.Fatalf("went on to answer after %v", d)
	}
	r.expectMissed("media_failed")
	r.free()
}

func TestLandlineCallerHangsUpWhileRinging(t *testing.T) {
	r := newRingRig(t, time.Minute)
	r.send("INVITE", "a")
	r.expect("a", 100)
	r.expect("a", 180)
	r.send("INVITE", "b") // the only line is taken while it rings
	r.expect("b", 100)
	r.expect("b", 486)
	r.expectMissed("line_busy")
	r.send("CANCEL", "a")
	r.expect("a", 200)
	r.expect("a", 487)
	r.expectMissed("caller_hung_up")
	r.free()
}

func TestLandlineHangUpHereWhileRinging(t *testing.T) {
	r := newRingRig(t, time.Minute)
	r.send("INVITE", "a")
	r.expect("a", 100)
	r.expect("a", 180)
	for len(r.ls.activeCalls()) == 0 {
		time.Sleep(time.Millisecond)
	}
	r.ls.call(r.ls.activeCalls()[0]["call_id"].(string)).hangup()
	r.expect("a", 480)
	r.expectMissed("caller_hung_up")
	r.free()
}

func TestLandlineUsesTheSameRingTimeAsWhatsApp(t *testing.T) {
	ls := newLandlineService(&server{log: slog.New(slog.NewTextHandler(io.Discard, nil))}, nil)
	for range 1000 {
		if d := ls.ringTime(); d < 5*time.Second || d > 8*time.Second {
			t.Fatalf("rings %v", d)
		}
	}
}
