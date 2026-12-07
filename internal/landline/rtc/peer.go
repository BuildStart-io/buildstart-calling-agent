// Package rtc is the landline media leg: one Pion PeerConnection per call with only G.711 (PCMU/PCMA),
// DTLS-SRTP, ICE and rtcp-mux, as Asterisk expects from a WebRTC endpoint. It is separate from the
// WhatsApp media code and shares no state or locks with it.
package rtc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/dtls/v3"
	"github.com/pion/interceptor"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"

	"wacalls/internal/landline/g711"
)

// FrameSamples is 20 ms at 8 kHz.
const FrameSamples = 160

// Config is shared by every call of the landline module.
type Config struct {
	ICEServers      []webrtc.ICEServer
	UDPPortMin      uint16 // 0 = any port
	UDPPortMax      uint16
	IncludeLoopback bool // tests only
	// Interfaces limits ICE to these interface names (e.g. ["eth0"]). Empty = every interface except
	// container/virtual bridges (docker*, br-*, veth*, virbr*, cni*, flannel*), whose addresses would be NAT'd.
	Interfaces []string
	// OfferSetup is the DTLS a=setup we offer on outbound calls: "active" (default, we are the DTLS
	// client as on inbound calls) or "actpass" (let the PBX choose).
	OfferSetup string
	Log        *slog.Logger
}

func interfaceAllowed(allow []string, name string) bool {
	if len(allow) > 0 {
		for _, a := range allow {
			if a == name {
				return true
			}
		}
		return false
	}
	for _, p := range []string{"docker", "br-", "veth", "virbr", "cni", "flannel", "tailscale", "wg"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}

// Engine builds peers with a fixed G.711-only codec set.
type Engine struct {
	api *webrtc.API
	cfg Config
	log *slog.Logger
}

func NewEngine(cfg Config) (*Engine, error) {
	m := &webrtc.MediaEngine{}
	for _, c := range []struct {
		mime string
		pt   webrtc.PayloadType
	}{{webrtc.MimeTypePCMU, 0}, {webrtc.MimeTypePCMA, 8}} {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: c.mime, ClockRate: 8000, Channels: 1},
			PayloadType:        c.pt,
		}, webrtc.RTPCodecTypeAudio); err != nil {
			return nil, err
		}
	}
	s := webrtc.SettingEngine{}
	if cfg.UDPPortMin > 0 && cfg.UDPPortMax >= cfg.UDPPortMin {
		if err := s.SetEphemeralUDPPortRange(cfg.UDPPortMin, cfg.UDPPortMax); err != nil {
			return nil, err
		}
	}
	s.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	// Only AES_CM_128_HMAC_SHA1_80, the mandatory WebRTC profile. When the PBX is the DTLS client (our
	// outbound calls) we choose the profile, and Pion would otherwise pick AES-GCM, which Asterisk builds
	// can negotiate but not decrypt: the PBX then hears nothing from us while we still hear it.
	s.SetSRTPProtectionProfiles(dtls.SRTP_AES128_CM_HMAC_SHA1_80)
	s.SetIncludeLoopbackCandidate(cfg.IncludeLoopback)
	s.SetInterfaceFilter(func(name string) bool {
		return cfg.IncludeLoopback && name == "lo" || interfaceAllowed(cfg.Interfaces, name)
	})
	s.SetICETimeouts(10*time.Second, 25*time.Second, 2*time.Second)
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	reg := &interceptor.Registry{}
	reg.Add(g711FilterFactory{})
	return &Engine{api: webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithSettingEngine(s), webrtc.WithInterceptorRegistry(reg)), cfg: cfg, log: log}, nil
}

// Stats are per-call media counters for end-of-call logging.
type Stats struct {
	Codec              string `json:"codec"`
	PacketsIn          uint64 `json:"packets_in"`
	PacketsOut         uint64 `json:"packets_out"`
	PacketsSkipped     uint64 `json:"packets_skipped"`
	FirstRTPAfterMs    int64  `json:"first_rtp_after_ms"`
	ICEState           string `json:"ice_state"`
	SelectedCandidates string `json:"selected_pair,omitempty"`
}

// Peer is the media side of one call.
type Peer struct {
	pc      *webrtc.PeerConnection
	track   *webrtc.TrackLocalStaticSample
	sender  *webrtc.RTPSender
	codec   g711.Codec
	log     *slog.Logger
	created time.Time

	onAudio atomic.Pointer[func(pcm []int16)]
	// OnFailed is called once if ICE/DTLS fails or disconnects for good.
	OnFailed func(reason string)

	lastRTP    atomic.Int64
	firstRTP   atomic.Int64
	packetsIn  atomic.Uint64
	packetsOut atomic.Uint64
	badPackets atomic.Uint64
	failOnce   sync.Once
	closeOnce  sync.Once
	stop       chan struct{}
}

var rtpmapRe = regexp.MustCompile(`(?im)^a=rtpmap:(\d+)\s+(PCMU|PCMA)/8000`)

// pickCodec returns the first G.711 codec in the offer's audio m-line order.
func pickCodec(sdp string) (g711.Codec, error) {
	var order []string
	for _, ln := range strings.Split(sdp, "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "m=audio ") {
			f := strings.Fields(ln)
			if len(f) > 3 {
				order = f[3:]
			}
			break
		}
	}
	names := map[string]string{"0": "PCMU", "8": "PCMA"}
	for _, m := range rtpmapRe.FindAllStringSubmatch(sdp, -1) {
		names[m[1]] = strings.ToUpper(m[2])
	}
	for _, pt := range order {
		switch names[pt] {
		case "PCMU":
			return g711.PCMU, nil
		case "PCMA":
			return g711.PCMA, nil
		}
	}
	return 0, errors.New("rtc: offer has no PCMU or PCMA audio")
}

func mimeFor(c g711.Codec) string {
	if c == g711.PCMA {
		return webrtc.MimeTypePCMA
	}
	return webrtc.MimeTypePCMU
}

func (e *Engine) newPeer(codec g711.Codec) (*Peer, error) {
	pc, err := e.api.NewPeerConnection(webrtc.Configuration{
		ICEServers:    e.cfg.ICEServers,
		BundlePolicy:  webrtc.BundlePolicyMaxBundle,
		RTCPMuxPolicy: webrtc.RTCPMuxPolicyRequire,
	})
	if err != nil {
		return nil, err
	}
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: mimeFor(codec), ClockRate: 8000, Channels: 1}, "audio", "landline")
	if err != nil {
		_ = pc.Close()
		return nil, err
	}
	p := &Peer{pc: pc, track: track, codec: codec, log: e.log, created: time.Now(), stop: make(chan struct{})}
	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		go p.safe("readRTP", func() { p.readLoop(t) })
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s == webrtc.PeerConnectionStateFailed || (s == webrtc.PeerConnectionStateClosed && !p.closed()) {
			p.fail("media_" + s.String())
		}
	})
	return p, nil
}

func (p *Peer) safe(where string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("landline media panic recovered", "where", where, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
			p.fail("panic")
		}
	}()
	fn()
}

func (p *Peer) closed() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

func (p *Peer) fail(reason string) {
	p.failOnce.Do(func() {
		if p.OnFailed != nil && !p.closed() {
			go p.OnFailed(reason)
		}
	})
}

func gather(ctx context.Context, pc *webrtc.PeerConnection, sd webrtc.SessionDescription) (string, error) {
	done := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(sd); err != nil {
		return "", err
	}
	gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case <-done:
	case <-gctx.Done(): // use whatever candidates we have; host candidates are enough on a public IP
	}
	return withDefaultCandidate(pc.LocalDescription().SDP), nil
}

// withDefaultCandidate replaces Pion's placeholder "c=IN IP4 0.0.0.0" / "m=audio 9" with a real gathered
// candidate, as browsers do. Asterisk (pjmedia) treats a 0.0.0.0 connection address in an offer as
// "call on hold" and answers recvonly, which silences the PBX -> engine direction.
func withDefaultCandidate(sdp string) string {
	var ip, port, best string
	for _, ln := range strings.Split(sdp, "\n") {
		ln = strings.TrimSpace(ln)
		if !strings.HasPrefix(ln, "a=candidate:") {
			continue
		}
		f := strings.Fields(ln)
		// a=candidate:<foundation> <component> <transport> <priority> <ip> <port> typ <type>
		if len(f) < 8 || f[1] != "1" || !strings.EqualFold(f[2], "udp") || strings.Contains(f[4], ":") {
			continue
		}
		typ := f[7]
		if best == "" || (typ == "srflx" && best != "srflx") {
			ip, port, best = f[4], f[5], typ
		}
	}
	if ip == "" {
		return sdp
	}
	sdp = strings.ReplaceAll(sdp, "c=IN IP4 0.0.0.0", "c=IN IP4 "+ip)
	return strings.Replace(sdp, "m=audio 9 ", "m=audio "+port+" ", 1)
}

// Answer builds the media leg for an inbound call from the PBX's SDP offer and returns our SDP answer
// with all ICE candidates (SIP has no trickle here).
func (e *Engine) Answer(ctx context.Context, offer string) (*Peer, string, error) {
	codec, err := pickCodec(offer)
	if err != nil {
		return nil, "", err
	}
	p, err := e.newPeer(codec)
	if err != nil {
		return nil, "", err
	}
	if err := p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		p.Close()
		return nil, "", fmt.Errorf("rtc: remote offer: %w", err)
	}
	sender, err := p.pc.AddTrack(p.track)
	if err != nil {
		p.Close()
		return nil, "", err
	}
	p.sender = sender
	ans, err := p.pc.CreateAnswer(nil)
	if err != nil {
		p.Close()
		return nil, "", err
	}
	sdp, err := gather(ctx, p.pc, ans)
	if err != nil {
		p.Close()
		return nil, "", err
	}
	return p, sdp, nil
}

// Offer builds the media leg for an outbound call and returns our SDP offer (PCMU preferred, PCMA allowed).
func (e *Engine) Offer(ctx context.Context) (*Peer, string, error) {
	p, err := e.newPeer(g711.PCMU)
	if err != nil {
		return nil, "", err
	}
	tr, err := p.pc.AddTransceiverFromTrack(p.track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
	if err != nil {
		p.Close()
		return nil, "", err
	}
	p.sender = tr.Sender()
	off, err := p.pc.CreateOffer(nil)
	if err != nil {
		p.Close()
		return nil, "", err
	}
	sdp, err := gather(ctx, p.pc, off)
	if err != nil {
		p.Close()
		return nil, "", err
	}
	// Offer setup:active so we are always the DTLS client, as on inbound calls (where we answer active).
	// The PBX then answers passive and Pion follows the remote's role.
	if e.cfg.OfferSetup != "actpass" {
		sdp = strings.ReplaceAll(sdp, "a=setup:actpass", "a=setup:active")
	}
	return p, sdp, nil
}

// SetAnswer applies the PBX's SDP answer to an outbound call. Call before StartSending.
// The track's codec is switched to the PBX's preferred G.711 codec BEFORE the answer is applied: Pion
// rejects an answer that lacks the track's codec, and a swap after the answer does not reach the wire.
func (p *Peer) SetAnswer(answer string) error {
	codec, err := pickCodec(answer)
	if err != nil {
		return err
	}
	if codec != p.codec {
		track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: mimeFor(codec), ClockRate: 8000, Channels: 1}, "audio", "landline")
		if err != nil {
			return err
		}
		if err := p.sender.ReplaceTrack(track); err != nil {
			return err
		}
		p.track, p.codec = track, codec
	}
	return p.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer})
}

func (p *Peer) readLoop(t *webrtc.TrackRemote) {
	codec := g711.PCMU
	if strings.EqualFold(t.Codec().MimeType, webrtc.MimeTypePCMA) {
		codec = g711.PCMA
	}
	buf := make([]int16, 0, FrameSamples)
	consecutiveErrs := 0
	for {
		pkt, _, err := t.ReadRTP()
		if err != nil {
			// A packet with a payload type that was never negotiated (Asterisk sends comfort noise, PT 13,
			// even when it is not in the SDP) makes Pion return an error for THAT packet only; the track
			// keeps its codec and the next audio packet reads normally. Ending the loop here silenced the
			// caller for the rest of the call. Stop only when the track is really closed.
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) || p.closed() {
				return
			}
			p.badPackets.Add(1)
			if consecutiveErrs++; consecutiveErrs > 500 { // ~10 s of nothing but errors: give up
				p.log.Warn("landline media read failing; stopping reader", "err", err)
				return
			}
			continue
		}
		consecutiveErrs = 0
		now := time.Now().UnixNano()
		p.lastRTP.Store(now)
		if p.firstRTP.Load() == 0 {
			p.firstRTP.Store(now)
		}
		p.packetsIn.Add(1)
		// Only G.711 audio: comfort noise (13) and DTMF events (101) are not speech.
		if pkt.PayloadType != uint8(g711.PCMU) && pkt.PayloadType != uint8(g711.PCMA) {
			continue
		}
		if fn := p.onAudio.Load(); fn != nil && len(pkt.Payload) > 0 {
			buf = codec.Decode(buf[:0], pkt.Payload)
			(*fn)(append([]int16(nil), buf...))
		}
	}
}

// SetOnAudio sets the receiver of decoded caller audio (8 kHz, 20 ms frames). It is called from the
// RTP read goroutine and may be set at any time, including after media has started.
func (p *Peer) SetOnAudio(fn func(pcm []int16)) { p.onAudio.Store(&fn) }

// StartSending writes one 20 ms frame from next() every 20 ms until the peer is closed.
// next must return exactly FrameSamples samples (silence when there is nothing to say).
func (p *Peer) StartSending(next func() []int16) {
	go p.safe("sendRTP", func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		enc := make([]byte, 0, FrameSamples)
		for {
			select {
			case <-p.stop:
				return
			case <-tick.C:
				pcm := next()
				enc = p.codec.Encode(enc[:0], pcm)
				if err := p.track.WriteSample(media.Sample{Data: append([]byte(nil), enc...), Duration: 20 * time.Millisecond}); err == nil {
					p.packetsOut.Add(1)
				}
			}
		}
	})
}

// SinceLastRTP is how long since the last inbound RTP packet (or since creation if none yet).
func (p *Peer) SinceLastRTP() time.Duration {
	if t := p.lastRTP.Load(); t > 0 {
		return time.Since(time.Unix(0, t))
	}
	return time.Since(p.created)
}

// Stats returns media counters.
func (p *Peer) Stats() Stats {
	s := Stats{Codec: mimeFor(p.codec), PacketsIn: p.packetsIn.Load(), PacketsOut: p.packetsOut.Load(), PacketsSkipped: p.badPackets.Load(), ICEState: p.pc.ICEConnectionState().String()}
	if f := p.firstRTP.Load(); f > 0 {
		s.FirstRTPAfterMs = (f - p.created.UnixNano()) / int64(time.Millisecond)
	}
	if p.sender != nil && p.sender.Transport() != nil {
		if pair, err := p.sender.Transport().ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
			s.SelectedCandidates = pair.String()
		}
	}
	return s
}

// Close tears down the peer; safe to call more than once.
func (p *Peer) Close() {
	p.closeOnce.Do(func() {
		close(p.stop)
		_ = p.pc.Close()
	})
}
