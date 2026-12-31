package call

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"wacalls/internal/voip/core"
	"wacalls/internal/voip/transport"
	"wacalls/internal/voip/wanode"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

// Call diagnostics: what happened on one call, step by step, so a call with no caller audio can be explained from
// the log afterwards. It only observes: nothing here changes what is sent or how a call is handled.

// callDiag is a leaf lock: it is safe to use while holding CallManager.mu.
type callDiag struct {
	mu        sync.Mutex
	startedAt time.Time
	acceptAt  time.Time

	sent    map[string]string // stanza we sent -> "waiting" | "ok" | "error ..." | "no reply"
	peer    map[string]int    // signalling stanzas received from the other side
	devices []string          // caller devices the accept was encrypted for

	rtcp, audio, otherRTP, notReady  int
	decryptErrs, decodeErrs, decoded int
	firstAudioAt                     time.Time
	lastDecryptErr                   string
	seenSsrc                         uint32
	late, missed                     int
}

// Diagnostics is the summary written to the log and sent with call.missed.
type Diagnostics struct {
	Verdict        string                `json:"verdict"`
	State          string                `json:"state"`
	EndReason      string                `json:"end_reason,omitempty"`
	AnswerDelayMs  int64                 `json:"answer_delay_ms"`  // offer -> we accepted (-1 = never)
	AnsweredForMs  int64                 `json:"answered_for_ms"`  // accepted -> now
	FirstAudioMs   int64                 `json:"first_audio_ms"`   // accepted/started -> first caller audio packet (-1 = none)
	HasCallKey     bool                  `json:"has_call_key"`     // the offer's encryption key could be read
	Sent           map[string]string     `json:"sent"`             // our stanzas and WhatsApp's answer to each
	FromPeer       map[string]int        `json:"from_peer"`        // stanzas the caller's phone sent us
	AcceptDevices  []string              `json:"accept_devices"`   // caller devices the accept was encrypted for
	Relays         []transport.RelayStat `json:"relays"`           // media servers: did we and the caller reach them
	PacketsOut     int                   `json:"packets_out"`      // audio packets we sent
	AudioIn        int                   `json:"audio_packets_in"` // audio packets from the caller
	AudioDecoded   int                   `json:"audio_decoded"`    // of those, decrypted and decoded
	DecryptErrors  int                   `json:"decrypt_errors"`   //
	DecodeErrors   int                   `json:"decode_errors"`    //
	LastDecryptErr string                `json:"last_decrypt_error,omitempty"`
	RtcpIn         int                   `json:"rtcp_in"`           //
	OtherRtpIn     int                   `json:"other_rtp_in"`      //
	DroppedEarly   int                   `json:"dropped_not_ready"` // audio before our keys were ready
	ExpectedSsrc   uint32                `json:"expected_ssrc"`
	SeenSsrc       uint32                `json:"seen_ssrc"`
	AudioLate      int                   `json:"audio_late"`   // packets that arrived out of order (put back in order)
	AudioMissed    int                   `json:"audio_missed"` // packets that never came, or too late to use
}

func (d *callDiag) begin() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.startedAt, d.acceptAt, d.firstAudioAt = time.Now(), time.Time{}, time.Time{}
	d.sent, d.peer, d.devices = map[string]string{}, map[string]int{}, nil
	d.rtcp, d.audio, d.otherRTP, d.notReady = 0, 0, 0, 0
	d.decryptErrs, d.decodeErrs, d.decoded = 0, 0, 0
	d.lastDecryptErr, d.seenSsrc = "", 0
	d.late, d.missed = 0, 0
}

func (d *callDiag) accepted() {
	d.mu.Lock()
	d.acceptAt = time.Now()
	d.mu.Unlock()
}

func (d *callDiag) setSent(what, result string) {
	d.mu.Lock()
	if d.sent == nil {
		d.sent = map[string]string{}
	}
	d.sent[what] = result
	d.mu.Unlock()
}

func (d *callDiag) count(n *int) {
	d.mu.Lock()
	*n++
	d.mu.Unlock()
}

func (d *callDiag) audioPacket(ssrc uint32) (first bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.audio++
	d.seenSsrc = ssrc
	if d.firstAudioAt.IsZero() {
		d.firstAudioAt = time.Now()
		return true
	}
	return false
}

func (d *callDiag) decryptFailed(err error) (first bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.decryptErrs++
	d.lastDecryptErr = err.Error()
	return d.decryptErrs == 1
}

func (d *callDiag) decodeFailed() (first bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.decodeErrs++
	return d.decodeErrs == 1
}

// NotePeerStanza records a call stanza from the other side (transport, relaylatency, preaccept, mute ...).
func (m *CallManager) NotePeerStanza(tag string) {
	m.diag.mu.Lock()
	if m.diag.peer == nil {
		m.diag.peer = map[string]int{}
	}
	m.diag.peer[tag]++
	m.diag.mu.Unlock()
}

// nodeAckSender is implemented by the real WhatsApp socket: same send, plus WhatsApp's answer to the stanza.
type nodeAckSender interface {
	SendNodeWithAck(ctx context.Context, node waBinary.Node, timeout time.Duration, onAck func(*waBinary.Node)) error
}

const ackWait = 10 * time.Second

// sendTracked sends a stanza exactly like SendNode and logs how WhatsApp answered it.
func (m *CallManager) sendTracked(ctx context.Context, what, callID string, node waBinary.Node) error {
	m.diag.setSent(what, "waiting")
	s, ok := m.sock.(nodeAckSender)
	if !ok {
		err := m.sock.SendNode(ctx, node)
		if err != nil {
			m.diag.setSent(what, "send failed: "+err.Error())
		}
		return err
	}
	sentAt := time.Now()
	err := s.SendNodeWithAck(ctx, node, ackWait, func(ack *waBinary.Node) {
		res := ackResult(ack)
		m.setSentFor(callID, what, res)
		if res == "ok" {
			m.log.Info("call stanza acknowledged by WhatsApp", "stanza", what, "after_ms", time.Since(sentAt).Milliseconds())
			return
		}
		m.log.Warn("call stanza NOT accepted by WhatsApp", "stanza", what, "result", res, "after_ms", time.Since(sentAt).Milliseconds(), "reply", wanode.Describe(ack))
	})
	if err != nil {
		m.diag.setSent(what, "send failed: "+err.Error())
		m.log.Error("call stanza send failed", "stanza", what, "err", err)
	}
	return err
}

// setSentFor ignores answers that arrive after this manager moved on to another call.
func (m *CallManager) setSentFor(callID, what, result string) {
	m.mu.Lock()
	other := m.currentCall != nil && m.currentCall.CallID != callID
	m.mu.Unlock()
	if !other {
		m.diag.setSent(what, result)
	}
}

func ackResult(ack *waBinary.Node) string {
	switch {
	case ack == nil:
		return "no reply"
	case ack.Tag != "ack" && ack.Tag != "iq":
		return "connection lost (" + ack.Tag + ")"
	}
	if e := wanode.AttrString(ack.Attrs, "error"); e != "" {
		return "error " + e
	}
	return "ok"
}

// acceptProbe notes which caller devices the accept is encrypted for; everything is passed through unchanged.
type acceptProbe struct {
	core.VoipSocket
	m *CallManager
}

func (p acceptProbe) GetUSyncDevices(ctx context.Context, jids []types.JID) ([]types.JID, error) {
	out, err := p.VoipSocket.GetUSyncDevices(ctx, jids)
	if err != nil {
		p.m.log.Warn("accept: caller device lookup failed", "err", err)
	}
	return out, err
}

func (p acceptProbe) CreateParticipantNodes(ctx context.Context, devices []types.JID, key []byte, attrs waBinary.Attrs) ([]waBinary.Node, bool, error) {
	nodes, identity, err := p.VoipSocket.CreateParticipantNodes(ctx, devices, key, attrs)
	list := make([]string, len(devices))
	for i, d := range devices {
		list[i] = d.String()
	}
	p.m.diag.mu.Lock()
	p.m.diag.devices = list
	p.m.diag.mu.Unlock()
	p.m.log.Info("accept encrypted", "devices", strings.Join(list, ","), "nodes", len(nodes), "first_node", firstTo(nodes), "with_identity", identity, "err", err)
	return nodes, identity, err
}

func firstTo(nodes []waBinary.Node) string {
	if len(nodes) == 0 {
		return ""
	}
	return fmt.Sprint(nodes[0].Attrs["jid"])
}

// Diagnostics returns the current summary. Call it before the media is cleaned up.
func (m *CallManager) Diagnostics(c *CallInfo) Diagnostics {
	m.mu.Lock()
	out := m.outPacketCount
	var expected uint32
	if len(m.peerSsrcs) > 0 {
		expected = m.peerSsrcs[0]
	}
	if c == nil {
		c = m.currentCall
	}
	r := Diagnostics{AnswerDelayMs: -1, FirstAudioMs: -1, PacketsOut: out, ExpectedSsrc: expected}
	incoming := false
	if c != nil {
		r.State, r.EndReason = string(c.StateData.State), string(c.StateData.EndReason)
		r.HasCallKey = c.PeerEncryptionKey != nil || c.Direction == core.CallDirectionOutgoing
		incoming = c.Direction == core.CallDirectionIncoming
	}
	relay := m.relay
	m.mu.Unlock()

	if s, ok := relay.(interface{ Stats() []transport.RelayStat }); ok {
		r.Relays = s.Stats()
	}

	d := &m.diag
	d.mu.Lock()
	defer d.mu.Unlock()
	from := d.startedAt
	if !d.acceptAt.IsZero() {
		r.AnswerDelayMs = d.acceptAt.Sub(d.startedAt).Milliseconds()
		r.AnsweredForMs = time.Since(d.acceptAt).Milliseconds()
		from = d.acceptAt
	}
	if !d.firstAudioAt.IsZero() {
		r.FirstAudioMs = d.firstAudioAt.Sub(from).Milliseconds()
	}
	r.Sent, r.FromPeer = make(map[string]string, len(d.sent)), make(map[string]int, len(d.peer))
	for k, v := range d.sent {
		r.Sent[k] = v
	}
	for k, v := range d.peer {
		r.FromPeer[k] = v
	}
	r.AcceptDevices = append([]string{}, d.devices...)
	r.AudioIn, r.AudioDecoded, r.DecryptErrors, r.DecodeErrors = d.audio, d.decoded, d.decryptErrs, d.decodeErrs
	r.RtcpIn, r.OtherRtpIn, r.DroppedEarly = d.rtcp, d.otherRTP, d.notReady
	r.LastDecryptErr, r.SeenSsrc = d.lastDecryptErr, d.seenSsrc
	r.AudioLate, r.AudioMissed = d.late, d.missed
	r.Verdict = verdict(r, incoming)
	return r
}

// verdict names the first step that went wrong, in call order.
func verdict(r Diagnostics, incoming bool) string {
	if r.AudioDecoded > 0 {
		return "ok"
	}
	if incoming && !r.HasCallKey {
		return "offer_key_not_readable"
	}
	if incoming && r.AnswerDelayMs < 0 {
		return "ended_before_answer"
	}
	accept := r.Sent["accept"]
	if strings.HasPrefix(accept, "send failed") || (incoming && accept == "") {
		return "accept_not_sent"
	}
	if strings.HasPrefix(accept, "error") {
		return "accept_rejected_by_whatsapp"
	}
	open, peerSeen := 0, false
	for _, s := range r.Relays {
		if s.Opened {
			open++
		}
		peerSeen = peerSeen || s.PeerBindings > 0 || s.Media > 0
	}
	switch {
	case open == 0:
		return "no_media_server_reached"
	case r.DroppedEarly > 0 && r.AudioIn == 0:
		return "audio_arrived_before_keys_ready"
	case r.DecryptErrors > 0:
		return "caller_audio_decrypt_failed"
	case r.AudioIn > 0:
		return "caller_audio_decode_failed"
	case peerSeen:
		return "caller_joined_but_sent_no_audio"
	case accept == "waiting" || accept == "no reply" || strings.HasPrefix(accept, "connection lost"):
		return "accept_not_acknowledged_and_caller_never_joined"
	}
	return "caller_never_joined_media"
}
