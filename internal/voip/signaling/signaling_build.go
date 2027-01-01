package signaling

import (
	"context"
	"fmt"
	"wacalls/internal/voip/core"
	"wacalls/internal/voip/wanode"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

var (
	capabilityOffer = []byte{0x01, 0x05, 0xf7, 0x09, 0xe0, 0xfa, 0x53}
	// What WhatsApp Web says about itself when it answers a call; this server is linked the same way.
	capabilityWebAccept    = []byte{0x01, 0x05, 0xf7, 0x09, 0xe0, 0xbb, 0x13}
	capabilityWebPreaccept = []byte{0x01, 0x05, 0xf7, 0x09, 0xe0, 0xbb, 0x07}
)

func BuildOfferStanza(ctx context.Context, sock core.VoipSocket, callID string, callKey []byte, peerJid types.JID, isVideo bool) (waBinary.Node, error) {
	creator := sock.OwnLID()
	if creator.IsEmpty() {
		creator = sock.OwnPN()
	}

	rawDevices, err := sock.GetUSyncDevices(ctx, []types.JID{peerJid})
	if err != nil {
		return waBinary.Node{}, fmt.Errorf("usync devices: %w", err)
	}
	if err := sock.AssertSessions(ctx, rawDevices, false); err != nil {
		return waBinary.Node{}, fmt.Errorf("assert sessions: %w", err)
	}

	destinations, includeDeviceIdentity, err := sock.CreateParticipantNodes(ctx, rawDevices, callKey, waBinary.Attrs{"count": "0"})
	if err != nil {
		return waBinary.Node{}, fmt.Errorf("participant nodes: %w", err)
	}

	var offerContent []waBinary.Node

	if token, err := sock.GetTCToken(ctx, wanode.MustJID(wanode.CleanJID(peerJid.String()))); err == nil && len(token) > 0 {
		offerContent = append(offerContent, waBinary.Node{Tag: "privacy", Content: token})
	}

	offerContent = append(offerContent,
		waBinary.Node{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "8000"}},
		waBinary.Node{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "16000"}},
	)
	if isVideo {
		offerContent = append(offerContent, waBinary.Node{Tag: "video", Attrs: waBinary.Attrs{
			"enc": "vp8", "dec": "vp8", "orientation": "0",
			"screen_width": "1920", "screen_height": "1080", "device_orientation": "0",
		}})
	}
	offerContent = append(offerContent,
		waBinary.Node{Tag: "net", Attrs: waBinary.Attrs{"medium": "3"}},
		waBinary.Node{Tag: "capability", Attrs: waBinary.Attrs{"ver": "1"}, Content: capabilityOffer},
		waBinary.Node{Tag: "destination", Content: destinations},
		waBinary.Node{Tag: "encopt", Attrs: waBinary.Attrs{"keygen": "2"}},
	)
	if includeDeviceIdentity {
		if di, ok := sock.AccountDeviceIdentityNode(); ok {
			offerContent = append(offerContent, di)
		}
	}

	return waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"to": peerJid, "id": GenerateCallStanzaID()},
		Content: []waBinary.Node{{
			Tag:     "offer",
			Attrs:   waBinary.Attrs{"call-id": callID, "call-creator": creator},
			Content: offerContent,
		}},
	}, nil
}

// CallerDevice is the exact device an incoming call came from: the caller's phone, or a linked one such as WhatsApp Web.
func CallerDevice(peerJid, callCreator types.JID) types.JID {
	if peerJid.Device == 0 && callCreator.Device != 0 {
		return callCreator
	}
	return peerJid
}

// AddressTo sends a call stanza to one exact device. The builders below address the main phone by default.
func AddressTo(device types.JID, node waBinary.Node) waBinary.Node {
	node.Attrs["to"] = device
	return node
}

// BuildAcceptStanza answers an incoming call the way WhatsApp Web does. It carries no call key and no device identity:
// both sides use the key the caller sent in the offer, and callers' phones ignored an accept with a key of its own.
// Same shape as github.com/oxidezap/whatsapp-rust (wacore/src/stanza/call.rs, build_accept).
func BuildAcceptStanza(callID string, caller, callCreator types.JID, isVideo bool) waBinary.Node {
	content := []waBinary.Node{{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "16000"}}}
	if isVideo {
		content = append(content, waBinary.Node{Tag: "video", Attrs: waBinary.Attrs{"enc": "vp8"}})
	}
	content = append(content,
		waBinary.Node{Tag: "net", Attrs: waBinary.Attrs{"medium": "2"}},
		waBinary.Node{Tag: "encopt", Attrs: waBinary.Attrs{"keygen": "2"}},
		waBinary.Node{Tag: "capability", Attrs: waBinary.Attrs{"ver": "1"}, Content: capabilityWebAccept},
	)
	return AddressTo(caller, callWrap(caller, waBinary.Node{
		Tag:     "accept",
		Attrs:   waBinary.Attrs{"call-id": callID, "call-creator": callCreator},
		Content: content,
	}))
}

// BuildIncomingPreacceptStanza tells the caller that an incoming call is ringing here, as WhatsApp Web does.
func BuildIncomingPreacceptStanza(callID string, caller, callCreator types.JID) waBinary.Node {
	return AddressTo(caller, callWrap(caller, waBinary.Node{
		Tag:   "preaccept",
		Attrs: waBinary.Attrs{"call-id": callID, "call-creator": callCreator},
		Content: []waBinary.Node{
			{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "16000"}},
			{Tag: "encopt", Attrs: waBinary.Attrs{"keygen": "2"}},
			{Tag: "capability", Attrs: waBinary.Attrs{"ver": "1"}, Content: capabilityWebPreaccept},
		},
	}))
}

func BuildTerminateStanza(peerJid types.JID, callID string, callCreator types.JID) waBinary.Node {
	return callWrap(peerJid, waBinary.Node{
		Tag:   "terminate",
		Attrs: waBinary.Attrs{"call-id": callID, "call-creator": callCreator},
	})
}

func BuildRejectStanza(peerJid types.JID, callID string, callCreator types.JID) waBinary.Node {
	return callWrap(peerJid, waBinary.Node{
		Tag:   "reject",
		Attrs: waBinary.Attrs{"call-id": callID, "call-creator": callCreator},
	})
}

func BuildPreacceptStanza(peerJid types.JID, callID string, callCreator types.JID) waBinary.Node {
	cleanPeer := wanode.MustJID(wanode.CleanJID(peerJid.String()))
	return waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"to": cleanPeer, "id": GenerateCallStanzaID()},
		Content: []waBinary.Node{{
			Tag:   "preaccept",
			Attrs: waBinary.Attrs{"call-id": callID, "call-creator": callCreator},
			Content: []waBinary.Node{
				{Tag: "audio", Attrs: waBinary.Attrs{"enc": "opus", "rate": "16000"}},
				{Tag: "net", Attrs: waBinary.Attrs{"medium": "3"}},
				{Tag: "capability", Attrs: waBinary.Attrs{"ver": "1"}, Content: capabilityOffer},
				{Tag: "encopt", Attrs: waBinary.Attrs{"keygen": "2"}},
			},
		}},
	}
}

func CreateCallAck(nodeID string, peerJid types.JID, typ string) waBinary.Node {
	return waBinary.Node{
		Tag:   "ack",
		Attrs: waBinary.Attrs{"id": nodeID, "to": peerJid, "class": "call", "type": typ},
	}
}

type RelayLatencyEntry struct {
	RelayName    string
	Latency      int
	AddressBytes []byte
}

func BuildRelayLatencyStanza(peerJid types.JID, callID string, callCreator types.JID, relays []RelayLatencyEntry, destinationJids []types.JID) waBinary.Node {
	seen := map[string]bool{}
	var teNodes []waBinary.Node
	for _, r := range relays {
		if r.RelayName == "" || seen[r.RelayName] {
			continue
		}
		seen[r.RelayName] = true
		encodedLatency := 0x2000000 + r.Latency
		te := waBinary.Node{
			Tag:   "te",
			Attrs: waBinary.Attrs{"latency": fmt.Sprintf("%d", encodedLatency), "relay_name": r.RelayName},
		}
		if len(r.AddressBytes) > 0 {
			te.Content = r.AddressBytes
		}
		teNodes = append(teNodes, te)
	}

	content := append([]waBinary.Node(nil), teNodes...)
	if len(destinationJids) > 0 {
		var dst []waBinary.Node
		for _, jid := range destinationJids {
			dst = append(dst, waBinary.Node{Tag: "to", Attrs: waBinary.Attrs{"jid": jid}})
		}
		content = append(content, waBinary.Node{Tag: "destination", Content: dst})
	}

	return callWrap(peerJid, waBinary.Node{
		Tag:     "relaylatency",
		Attrs:   waBinary.Attrs{"call-id": callID, "call-creator": callCreator},
		Content: content,
	})
}

func BuildTransportStanza(peerJid types.JID, callID string, callCreator types.JID) waBinary.Node {
	return callWrap(peerJid, waBinary.Node{
		Tag: "transport",
		Attrs: waBinary.Attrs{
			"call-id": callID, "call-creator": callCreator,
			"transport-message-type": "0", "p2p-cand-round": "0",
		},
		Content: []waBinary.Node{{Tag: "net", Attrs: waBinary.Attrs{"medium": "2", "protocol": "0"}}},
	})
}

func BuildTransportReplyStanza(peerJid types.JID, callID string, callCreator types.JID) waBinary.Node {
	cleanPeer := wanode.MustJID(wanode.CleanJID(peerJid.String()))
	return waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"to": cleanPeer, "id": GenerateCallStanzaID()},
		Content: []waBinary.Node{{
			Tag: "transport",
			Attrs: waBinary.Attrs{
				"call-id":                callID,
				"call-creator":           callCreator,
				"transport-message-type": "9",
			},
			Content: []waBinary.Node{{Tag: "net", Attrs: waBinary.Attrs{"medium": "2"}}},
		}},
	}
}

func BuildMuteV2Stanza(peerDeviceJid types.JID, callID string, callCreator types.JID, muteState int) waBinary.Node {
	cleanPeer := wanode.MustJID(wanode.CleanJID(peerDeviceJid.String()))
	return waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"to": cleanPeer, "id": GenerateCallStanzaID()},
		Content: []waBinary.Node{{
			Tag: "mute_v2",
			Attrs: waBinary.Attrs{
				"call-id": callID, "call-creator": callCreator,
				"mute-state": fmt.Sprintf("%d", muteState),
			},
		}},
	}
}

func BuildAcceptReceiptStanza(peerDeviceJid types.JID, acceptMsgID, callID string, callCreator, ourJid types.JID) waBinary.Node {
	return waBinary.Node{
		Tag:   "receipt",
		Attrs: waBinary.Attrs{"to": peerDeviceJid, "id": acceptMsgID, "from": ourJid},
		Content: []waBinary.Node{{
			Tag:   "accept",
			Attrs: waBinary.Attrs{"call-id": callID, "call-creator": callCreator},
		}},
	}
}

func callWrap(to types.JID, inner waBinary.Node) waBinary.Node {
	cleanTo := wanode.MustJID(wanode.CleanJID(to.String()))
	return waBinary.Node{
		Tag:     "call",
		Attrs:   waBinary.Attrs{"to": cleanTo, "id": GenerateCallStanzaID()},
		Content: []waBinary.Node{inner},
	}
}
