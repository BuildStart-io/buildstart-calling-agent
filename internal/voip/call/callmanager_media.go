package call

import (
	"time"
	"wacalls/internal/ambience"
	"wacalls/internal/voip/core"
	"wacalls/internal/voip/media"
	"wacalls/internal/voip/transport"
)

func (m *CallManager) initCodec() {
	if m.codec != nil {
		return
	}
	codec, err := media.NewMLowCodec(media.DefaultCodecOptions)
	if err != nil {
		m.log.Warn("MLow codec unavailable — call will run signaling-only (no audio)", "err", err)
		return
	}
	m.codec = codec
}

func (m *CallManager) FeedCapturedPCM(data []float32) {
	if len(data) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.playQueue = append(m.playQueue, data...)
	m.lastCaptureAt = time.Now()
	m.lastPlayingAt = time.Now()
}

func (m *CallManager) FlushCapturedPCM() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.playQueue = nil
	m.wasPlaying = false
	m.wasSilent = true
	m.lastPlayingAt = time.Time{}
}

// Duck plays the agent softer (level below 1) or at full level again (1). The level changes over one frame, so there is no
// click. Calls that never use it send their audio unchanged.
func (m *CallManager) Duck(level float32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.duckTo == 0 {
		m.duckNow = 1
	}
	m.duckTo = level
}

// SetAmbience plays a soft background sound behind the agent for the whole call. Calls without one send their audio unchanged.
func (m *CallManager) SetAmbience(b *ambience.Bed) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ambience = b
}

// encodeLocked encodes the next frame for the caller, with the background sound when the call has one. frame is left as it is:
// it may be the shared silence.
func (m *CallManager) encodeLocked(frame []float32) ([]byte, error) {
	if m.ambience != nil {
		m.mixed = append(m.mixed[:0], frame...)
		m.ambience.Mix(m.mixed)
		frame = m.mixed
	}
	return m.codec.Encode(frame)
}

func (m *CallManager) duckLocked(frame []float32) {
	if m.duckTo == 0 || (m.duckTo == 1 && m.duckNow == 1) {
		return
	}
	step := (m.duckTo - m.duckNow) / float32(len(frame))
	for i := range frame {
		frame[i] *= m.duckNow + step*float32(i+1)
	}
	m.duckNow = m.duckTo
}

// IsPlayingAudio returns true if the call is actively transmitting agent speech to the peer,
// or has finished transmitting within a 350ms cooldown window to absorb room and phone speaker acoustic echo.
func (m *CallManager) IsPlayingAudio() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wasPlaying || len(m.playQueue) > 0 || (!m.lastPlayingAt.IsZero() && time.Since(m.lastPlayingAt) < 350*time.Millisecond)
}

// DrainPlaybackForTest simulates the RTP consumer thread draining playQueue at 16kHz
func (m *CallManager) DrainPlaybackForTest(samples int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.playQueue) >= samples {
		m.playQueue = m.playQueue[samples:]
		m.wasPlaying = true
		m.lastPlayingAt = time.Now()
	} else if len(m.playQueue) > 0 {
		m.playQueue = nil
		m.wasPlaying = false
		m.lastPlayingAt = time.Now()
	} else {
		m.wasPlaying = false
	}
}

func (m *CallManager) sendOpusFrameLocked(opus []byte) {
	if m.rtpSession == nil || m.srtpSession == nil {
		return
	}
	marker := !m.firstPacketSent
	pkt := m.rtpSession.CreatePacketWithDuration(opus, m.codec.FrameSize(), marker)
	if m.debeEnabled {
		pkt.Header.Extension = true
		pkt.Header.ExtensionProfile = 0xbede
		pkt.Header.ExtensionData = nil
	}
	m.firstPacketSent = true

	srtp, err := m.srtpSession.Protect(pkt)
	if err != nil {
		m.log.Debug("srtp protect error", "err", err)
		return
	}
	m.outPacketCount++
	if m.outPacketCount%50 == 1 {
		m.log.Info("transmitting audio packets to WhatsApp relay", "seq", pkt.Header.SequenceNumber, "total", m.outPacketCount, "bytes", len(srtp))
	}
	m.relay.Broadcast(srtp)
}

func (m *CallManager) startSilenceKeepaliveLocked() {
	if m.keepaliveStop != nil || m.codec == nil {
		return
	}
	stop := make(chan struct{})
	m.keepaliveStop = stop
	frameSize := m.codec.FrameSize()
	silence := make([]float32, frameSize)
	frame := make([]float32, frameSize)

	go func() {
		// Strict isochronous RTP ticker: 60ms frame size = 960 samples @ 16kHz
		ticker := time.NewTicker(60 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				m.mu.Lock()
				m.dispatchAudioFrameLocked(frame, silence, frameSize)
				m.mu.Unlock()
			}
		}
	}()
}

func (m *CallManager) dispatchAudioFrameLocked(frame, silence []float32, frameSize int) {
	if m.codec == nil || m.rtpSession == nil || m.srtpSession == nil || !m.relay.HasConnection() {
		return
	}

	// Instant zero-latency pre-buffer (1 frame = 960 samples @ 16kHz = 60ms)
	prebufferSamples := frameSize

	if !m.wasPlaying {
		if len(m.playQueue) >= prebufferSamples {
			m.wasPlaying = true
			m.lastPlayingAt = time.Now()
			copy(frame, m.playQueue[:frameSize])
			m.playQueue = m.playQueue[frameSize:]
			m.duckLocked(frame)
			m.wasSilent = false
			if opus, err := m.encodeLocked(frame); err == nil {
				m.sendOpusFrameLocked(opus)
			}
		} else {
			// In idle / pre-buffering state: send silence keepalive to maintain RTP heartbeat
			m.wasSilent = true
			if opus, err := m.encodeLocked(silence); err == nil {
				m.sendOpusFrameLocked(opus)
			}
		}
		return
	}

	// While actively playing:
	if len(m.playQueue) >= frameSize {
		m.lastPlayingAt = time.Now()
		copy(frame, m.playQueue[:frameSize])
		m.playQueue = m.playQueue[frameSize:]
		m.duckLocked(frame)
		m.wasSilent = false
		if opus, err := m.encodeLocked(frame); err == nil {
			m.sendOpusFrameLocked(opus)
		}
	} else if time.Since(m.lastCaptureAt) > 400*time.Millisecond {
		// Gemini turn has finished: flush trailing samples and return to idle
		m.lastPlayingAt = time.Now()
		if len(m.playQueue) > 0 {
			n := len(m.playQueue)
			copy(frame, m.playQueue)
			for i := n; i < frameSize; i++ {
				frame[i] = 0
			}
			m.duckLocked(frame)
			m.playQueue = nil
			m.wasPlaying = false
			m.wasSilent = true
			if opus, err := m.encodeLocked(frame); err == nil {
				m.sendOpusFrameLocked(opus)
			}
		} else {
			m.wasPlaying = false
			m.wasSilent = true
			if opus, err := m.encodeLocked(silence); err == nil {
				m.sendOpusFrameLocked(opus)
			}
		}
	} else {
		// Temporary jitter pause while Gemini is still streaming:
		// PRESERVE playQueue so partial syllables are NEVER destroyed!
		m.lastPlayingAt = time.Now()
		if opus, err := m.encodeLocked(silence); err == nil {
			m.sendOpusFrameLocked(opus)
		}
	}
}

func (m *CallManager) onRelayData(data []byte) {
	if transport.IsStunPacket(data) {
		return
	}
	if !transport.IsRtpPacket(data) {
		return
	}
	if len(data) < 12 {
		return
	}

	// Ignore multiplexed RTCP control packets (RFC 3550 packet types 200..208: SR, RR, SDES, BYE, etc.)
	if data[1] >= 200 && data[1] <= 208 {
		m.diag.count(&m.diag.rtcp)
		return
	}

	pt := data[1] & 0x7f
	if !core.IsAudioPayloadType(pt) {
		m.diag.count(&m.diag.otherRTP)
		m.log.Debug("ignoring non-audio RTP packet", "pt", pt)
		return
	}

	m.mu.Lock()
	if m.srtpSession == nil || m.codec == nil {
		m.mu.Unlock()
		m.diag.count(&m.diag.notReady)
		return
	}
	ssrc := uint32(data[8])<<24 | uint32(data[9])<<16 | uint32(data[10])<<8 | uint32(data[11])
	if ssrc == m.selfSsrc {
		m.mu.Unlock()
		return
	}
	if m.diag.audioPacket(ssrc) {
		m.log.Info("first caller audio packet received", "ssrc", ssrc, "expected_ssrc", firstSsrc(m.peerSsrcs), "pt", pt)
	}
	if !m.actualPeerSet {
		m.actualPeerSet = true
		if !containsSsrc(m.peerSsrcs, ssrc) {
			m.log.Info("detected peer ssrc from incoming media", "ssrc", ssrc)
			m.peerSsrcs = []uint32{ssrc}
			m.relay.SetSubscriptionSsrc(ssrc)
			go m.relay.ResendSubscriptions()
		}
	}
	if m.inbox == nil {
		m.inbox = &audioInbox{}
	}
	inbox := m.inbox
	m.mu.Unlock()

	m.receiveAudio(inbox, ssrc, uint16(data[2])<<8|uint16(data[3]), data)
}

// playPacket decrypts and decodes one packet of caller audio and hands it on. Packets must come in the order they were spoken.
func (m *CallManager) playPacket(data []byte) {
	m.mu.Lock()
	srtp, codec := m.srtpSession, m.codec
	m.mu.Unlock()
	if srtp == nil || codec == nil {
		return // the call has just ended
	}
	ssrc := uint32(data[8])<<24 | uint32(data[9])<<16 | uint32(data[10])<<8 | uint32(data[11])

	pkt, err := srtp.Unprotect(data)
	if err != nil {
		if m.diag.decryptFailed(err) {
			m.log.Warn("caller audio could not be decrypted (further errors are only counted)", "err", err, "ssrc", ssrc, "len", len(data))
		}
		m.log.Debug("srtp unprotect error", "err", err, "ssrc", ssrc, "len", len(data))
		return
	}
	if len(pkt.Payload) == 0 {
		return
	}
	pcm, err := codec.Decode(pkt.Payload)
	if err != nil {
		if m.diag.decodeFailed() {
			m.log.Warn("caller audio could not be decoded (further errors are only counted)", "err", err, "len", len(pkt.Payload))
		}
		m.log.Debug("opus decode error", "err", err)
		return
	}
	pcm = media.NormalizeFrame(pcm, codec.FrameSize())
	if len(pcm) > 0 {
		m.diag.count(&m.diag.decoded)
		m.mu.Lock()
		if call := m.currentCall; call != nil && !call.IsEnded() && call.Direction == core.CallDirectionOutgoing {
			stateChanged := false
			if call.StateData.State == core.CallStateRinging {
				if err := call.ApplyTransition(Transition{Type: TransitionRemoteAccepted}); err == nil {
					stateChanged = true
				}
			}
			if call.StateData.State == core.CallStateConnecting {
				if err := call.ApplyTransition(Transition{Type: TransitionMediaConnected}); err == nil {
					stateChanged = true
					m.startSilenceKeepaliveLocked()
					m.log.Info("outbound call ACTIVE via incoming peer audio (accept stanza delayed)", "call_id", call.CallID)
				}
			}
			if stateChanged {
				m.emitState()
			}
		}
		m.mu.Unlock()
	}
	if m.OnPeerAudio != nil {
		m.OnPeerAudio(pcm)
	}
}
