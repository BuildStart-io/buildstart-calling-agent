package call

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"wacalls/internal/voip/core"
	"wacalls/internal/voip/transport"

	waBinary "go.mau.fi/whatsmeow/binary"
)

func TestVerdictNamesFirstFailingStep(t *testing.T) {
	open := []transport.RelayStat{{Name: "a", Opened: true}}
	joined := []transport.RelayStat{{Name: "a", Opened: true, PeerBindings: 2}}
	ok := map[string]string{"accept": "ok"}
	base := Diagnostics{HasCallKey: true, AnswerDelayMs: 1300, Sent: ok, Relays: open}
	with := func(f func(*Diagnostics)) Diagnostics { d := base; f(&d); return d }
	cases := map[string]Diagnostics{
		"ok":                                              with(func(d *Diagnostics) { d.AudioDecoded = 5 }),
		"offer_key_not_readable":                          with(func(d *Diagnostics) { d.HasCallKey = false }),
		"ended_before_answer":                             with(func(d *Diagnostics) { d.AnswerDelayMs = -1 }),
		"accept_not_sent":                                 with(func(d *Diagnostics) { d.Sent = map[string]string{"accept": "send failed: x"} }),
		"accept_rejected_by_whatsapp":                     with(func(d *Diagnostics) { d.Sent = map[string]string{"accept": "error 400"} }),
		"no_media_server_reached":                         with(func(d *Diagnostics) { d.Relays = nil }),
		"audio_arrived_before_keys_ready":                 with(func(d *Diagnostics) { d.DroppedEarly = 3 }),
		"caller_audio_decrypt_failed":                     with(func(d *Diagnostics) { d.AudioIn, d.DecryptErrors = 3, 3 }),
		"caller_audio_decode_failed":                      with(func(d *Diagnostics) { d.AudioIn = 3 }),
		"caller_joined_but_sent_no_audio":                 with(func(d *Diagnostics) { d.Relays = joined }),
		"accept_not_acknowledged_and_caller_never_joined": with(func(d *Diagnostics) { d.Sent = map[string]string{"accept": "no reply"} }),
		"caller_never_joined_media":                       base,
	}
	for want, d := range cases {
		if got := verdict(d, true); got != want {
			t.Errorf("want %s, got %s", want, got)
		}
	}
}

type ackSocket struct {
	core.VoipSocket
	reply *waBinary.Node
	err   error
	sent  []waBinary.Node
}

func (s *ackSocket) SendNodeWithAck(_ context.Context, n waBinary.Node, _ time.Duration, on func(*waBinary.Node)) error {
	if s.err != nil {
		return s.err
	}
	s.sent = append(s.sent, n)
	on(s.reply)
	return nil
}

func TestSendTrackedRecordsReplyAndSendsNodeUnchanged(t *testing.T) {
	for want, s := range map[string]*ackSocket{
		"ok":                              {reply: &waBinary.Node{Tag: "ack"}},
		"error 433":                       {reply: &waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"error": "433"}}},
		"no reply":                        {},
		"connection lost (xmlstreamend)":  {reply: &waBinary.Node{Tag: "xmlstreamend"}},
		"send failed: websocket not open": {err: errors.New("websocket not open")},
	} {
		m := &CallManager{log: slog.Default(), sock: s}
		m.diag.begin()
		node := waBinary.Node{Tag: "call", Attrs: waBinary.Attrs{"id": "1"}}
		if err := m.sendTracked(context.Background(), "accept", "CID", node); !errors.Is(err, s.err) {
			t.Errorf("%s: unexpected error %v", want, err)
		}
		if got := m.Diagnostics(nil).Sent["accept"]; got != want {
			t.Errorf("want %q, got %q", want, got)
		}
		if s.err == nil && (len(s.sent) != 1 || s.sent[0].Tag != "call" || s.sent[0].Attrs["id"] != "1") {
			t.Errorf("%s: node was changed: %+v", want, s.sent)
		}
	}
}

func TestDiagnosticsCountsPacketsWithoutCall(t *testing.T) {
	m := &CallManager{log: slog.Default()}
	m.diag.begin()
	m.onRelayData([]byte{0x80, 205, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1})        // RTCP
	m.onRelayData([]byte{0x80, 0x80 | 120, 0, 1, 0, 0, 0, 0, 0, 0, 0, 1}) // audio before keys exist
	m.NotePeerStanza("transport")
	d := m.Diagnostics(nil)
	if d.RtcpIn != 1 || d.DroppedEarly != 1 || d.FromPeer["transport"] != 1 || d.AnswerDelayMs != -1 {
		t.Fatalf("unexpected diagnostics: %+v", d)
	}
}
