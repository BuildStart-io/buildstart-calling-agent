package call

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"wacalls/internal/voip/core"
	"wacalls/internal/voip/transport"
	"wacalls/internal/voip/wanode"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

// answerSocket records what is sent. Anything else the answer would need from WhatsApp panics: answering must not wait for lookups.
type answerSocket struct {
	core.VoipSocket
	mu     sync.Mutex
	sent   []waBinary.Node
	during func(tag string)
	queryC chan struct{}
}

func (s *answerSocket) add(n waBinary.Node) {
	tag := ""
	if c := wanode.NodeChildren(&n); len(c) > 0 {
		tag = c[0].Tag
	}
	if s.during != nil {
		s.during(tag)
	}
	s.mu.Lock()
	s.sent = append(s.sent, n)
	s.mu.Unlock()
}
func (s *answerSocket) SendNode(_ context.Context, n waBinary.Node) error { s.add(n); return nil }
func (s *answerSocket) SendNodeWithAck(_ context.Context, n waBinary.Node, _ time.Duration, _ func(*waBinary.Node)) error {
	s.add(n)
	return nil
}
func (s *answerSocket) Query(_ context.Context, n waBinary.Node) (*waBinary.Node, error) {
	s.add(n)
	s.queryC <- struct{}{}
	return nil, nil
}
func (s *answerSocket) OwnLID() types.JID { return wanode.MustJID("999:10@lid") }
func (s *answerSocket) OwnPN() types.JID  { return types.EmptyJID }

type openRelay struct{ open bool }

func (r *openRelay) SetOnConnected(func(string, int))        {}
func (r *openRelay) SetPids(int, int)                        {}
func (r *openRelay) SetSsrc(uint32)                          {}
func (r *openRelay) SetSubscriptionSsrc(uint32)              {}
func (r *openRelay) SetOnReceive(func([]byte))               {}
func (r *openRelay) ResendSubscriptions()                    {}
func (r *openRelay) ConfigureRelays([]transport.RelayConfig) {}
func (r *openRelay) Broadcast([]byte)                        {}
func (r *openRelay) HasConnection() bool                     { return r.open }
func (r *openRelay) ConnectedCount() int                     { return 1 }
func (r *openRelay) Cleanup()                                {}

func TestAnswerGoesToTheCallersDeviceBeforeAnyAudio(t *testing.T) {
	for _, caller := range []string{"123@lid", "123:15@lid"} {
		s := &answerSocket{queryC: make(chan struct{}, 4)}
		m := &CallManager{log: slog.Default(), sock: s, relay: &openRelay{open: true}}
		m.diag.begin()
		c := NewIncomingCall("CID", caller, caller, "", core.CallMediaTypeAudio)
		c.EncryptionKey, c.PeerEncryptionKey = make([]byte, 32), make([]byte, 32)
		c.RelayData = &core.RelayData{Endpoints: []core.RelayEndpoint{{RelayName: "bom", IP: "1.1.1.1"}}}
		m.currentCall = c
		// The media server opens at the worst moment: while the accept is being sent.
		s.during = func(tag string) {
			if tag == "accept" {
				m.onRelayConnected()
				if c.IsActive() {
					t.Errorf("%s: audio started before the accept was out", caller)
				}
			}
		}
		if err := m.AcceptCall(context.Background(), "CID"); err != nil {
			t.Fatal(err)
		}
		if !c.IsActive() {
			t.Errorf("%s: the call must be active after the accept", caller)
		}
		var tags []string
		for _, n := range s.sent {
			if to := n.Attrs["to"].(types.JID).String(); to != caller {
				t.Errorf("%s: %s went to %s", caller, wanode.NodeChildren(&n)[0].Tag, to)
			}
			tags = append(tags, wanode.NodeChildren(&n)[0].Tag)
		}
		if got := strings.Join(tags, " "); got != "accept transport mute_v2 relaylatency" {
			t.Errorf("%s: sent %q", caller, got)
		}
		var kids []string
		accept := wanode.NodeChildren(&s.sent[0])[0]
		for _, k := range wanode.NodeChildren(&accept) {
			kids = append(kids, k.Tag)
		}
		if got := strings.Join(kids, " "); got != "audio net encopt capability" {
			t.Errorf("%s: accept holds %q", caller, got)
		}
		if d := m.Diagnostics(c); len(d.AcceptDevices) != 1 || d.AcceptDevices[0] != caller {
			t.Errorf("accept devices: %v", d.AcceptDevices)
		}
		// Hanging up reaches the same device.
		s.sent, s.during = nil, nil
		if err := m.EndCall(context.Background(), core.EndCallReasonUserEnded); err != nil {
			t.Fatal(err)
		}
		<-s.queryC
		if n := s.sent[0]; n.Attrs["to"].(types.JID).String() != caller || wanode.NodeChildren(&n)[0].Tag != "terminate" {
			t.Errorf("%s: hang up sent %s", caller, n.String())
		}
	}
}

func TestCallWithUnreadableKeyKeepsRinging(t *testing.T) {
	s := &answerSocket{}
	m := &CallManager{log: slog.Default(), sock: s, relay: &openRelay{}}
	c := NewIncomingCall("CID", "123@lid", "123@lid", "", core.CallMediaTypeAudio)
	c.EncryptionKey = make([]byte, 32) // made up by us, the caller doesn't have it
	m.currentCall = c
	if err := m.AcceptCall(context.Background(), "CID"); !errors.Is(err, ErrNoCallKey) {
		t.Fatalf("got %v", err)
	}
	if c.StateData.State != core.CallStateIncomingRinging || len(s.sent) != 0 {
		t.Fatalf("state %s, sent %d", c.StateData.State, len(s.sent))
	}
}

// Calls we make hang up as before: to the main address.
func TestOutgoingHangUpUnchanged(t *testing.T) {
	s := &answerSocket{queryC: make(chan struct{}, 1)}
	m := &CallManager{log: slog.Default(), sock: s, relay: &openRelay{}}
	m.currentCall = NewOutgoingCall("CID", "123@lid", "999:10@lid", core.CallMediaTypeAudio)
	if err := m.EndCall(context.Background(), core.EndCallReasonUserEnded); err != nil {
		t.Fatal(err)
	}
	<-s.queryC
	if to := s.sent[0].Attrs["to"].(types.JID).String(); to != "123@lid" {
		t.Fatalf("went to %s", to)
	}
}
