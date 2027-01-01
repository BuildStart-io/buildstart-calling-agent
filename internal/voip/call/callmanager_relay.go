package call

import (
	"wacalls/internal/voip/core"
	"wacalls/internal/voip/transport"
)

type RelayTransport interface {
	SetSsrc(ssrc uint32)
	SetSubscriptionSsrc(ssrc uint32)
	SetPids(selfPid, peerPid int)
	SetOnConnected(fn func(ip string, port int))
	SetOnReceive(fn func(data []byte))
	ResendSubscriptions()
	ConfigureRelays(relays []transport.RelayConfig)
	Broadcast(data []byte)
	HasConnection() bool
	ConnectedCount() int
	Cleanup()
}

var _ RelayTransport = (*transport.SctpRelayManager)(nil)

func (m *CallManager) onRelayConnected() {
	m.mu.Lock()
	call := m.currentCall
	// Guard: if the call is already ended, ignore this late-firing OnOpen.
	if call == nil || call.IsEnded() {
		m.mu.Unlock()
		return
	}
	// Do NOT start audio yet if the call hasn't been accepted — the relay can connect
	// during the ring delay or while AcceptCall is still sending the accept. Sending RTP before the accept
	// stanza reaches WhatsApp means the peer can't decrypt our packets and drops the call
	// after ~5 s. AcceptCall itself calls startSilenceKeepaliveLocked when it runs.
	state := call.StateData.State
	if state == core.CallStateIncomingRinging || state == core.CallStateInitiating ||
		(call.Direction == core.CallDirectionIncoming && !m.acceptSent) {
		m.log.Info("relay connected before accept — deferring audio until AcceptCall", "call_id", call.CallID)
		m.mu.Unlock()
		return
	}
	m.startSilenceKeepaliveLocked()
	if state == core.CallStateConnecting {
		if err := call.ApplyTransition(Transition{Type: TransitionMediaConnected}); err == nil {
			m.emitState()
			m.log.Info("relay connected → active", "call_id", call.CallID)
		}
	}
	m.mu.Unlock()
}

func buildRelayConfigs(endpoints []core.RelayEndpoint) []transport.RelayConfig {
	seen := map[string]bool{}
	var relays []transport.RelayConfig
	for _, ep := range endpoints {
		if ep.Protocol != 0 {
			continue
		}
		if ep.Key == "" || ep.RawToken == nil {
			continue
		}
		key := ep.IP
		if seen[key] {
			continue
		}
		seen[key] = true
		name := ep.RelayName
		if name == "" {
			name = ep.IP
		}
		// WhatsApp says which port each server uses: 3478 for its own, 3480 for the ones inside internet providers.
		// On the wrong port a server never answers, and callers' phones prefer the one inside their own provider.
		port := ep.Port
		if port == 0 {
			port = 3478
		}
		relays = append(relays, transport.RelayConfig{
			IP: ep.IP, Port: port, Token: ep.Token, AuthToken: ep.AuthToken,
			RawAuthToken: ep.RawAuthToken, RawToken: ep.RawToken, Key: ep.Key,
			RelayID: ep.RelayID, Name: name, AuthTokenID: ep.AuthTokenID,
		})
	}
	return relays
}

func (m *CallManager) connectRelays(endpoints []core.RelayEndpoint) {
	relays := buildRelayConfigs(endpoints)
	if len(relays) == 0 {
		m.log.Error("no usable relay configs")
		return
	}
	m.mu.Lock()
	m.relay.SetSsrc(m.selfSsrc)
	m.relay.SetSubscriptionSsrc(firstSsrc(m.peerSsrcs))
	if m.currentCall != nil && m.currentCall.RelayData != nil {
		selfPid := 0
		peerPid := 0
		if m.currentCall.RelayData.SelfPid != nil {
			selfPid = *m.currentCall.RelayData.SelfPid
		}
		if m.currentCall.RelayData.PeerPid != nil {
			peerPid = *m.currentCall.RelayData.PeerPid
		}
		m.relay.SetPids(selfPid, peerPid)
	}
	m.mu.Unlock()
	m.relay.ConfigureRelays(relays)
	m.log.Info("relay configured", "connected", m.relay.ConnectedCount())
}

func (m *CallManager) cleanupMedia() {
	m.mu.Lock()
	codec := m.codec
	m.codec = nil
	if m.keepaliveStop != nil {
		close(m.keepaliveStop)
		m.keepaliveStop = nil
	}
	m.rtpSession = nil
	m.srtpSession = nil
	m.inbox = nil
	m.firstPacketSent = false
	m.initialTransportSent = false
	m.outgoingPreacceptSent = false
	m.actualPeerSet = false
	m.encodeBuf = nil
	m.encodeBufPos = 0
	m.mu.Unlock()

	m.relay.Cleanup()
	if codec != nil {
		codec.Close()
	}
}
