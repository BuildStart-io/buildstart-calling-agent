package call

import (
	"encoding/hex"
	"testing"

	"wacalls/internal/voip/signaling"

	waBinary "go.mau.fi/whatsmeow/binary"
)

// Addresses from a real offer: a server inside a Sri Lankan provider (port 3480), then WhatsApp's own in Mumbai (3478), IPv4 and IPv6.
func TestEachRelayGetsThePortWhatsAppGave(t *testing.T) {
	te := func(name, addr string) waBinary.Node {
		b, _ := hex.DecodeString(addr)
		return waBinary.Node{Tag: "te2", Attrs: waBinary.Attrs{"relay_name": name, "token_id": "0", "auth_token_id": "0", "c2r_rtt": "40"}, Content: b}
	}
	relay := waBinary.Node{Tag: "relay", Content: []waBinary.Node{
		{Tag: "token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("t")},
		{Tag: "auth_token", Attrs: waBinary.Attrs{"id": "0"}, Content: []byte("a")},
		{Tag: "key", Content: []byte("k")},
		te("fcmb3c02", "7dd6a1220d98"), te("fcmb3c02", "2404f00000000011faceb00c33334df00d98"),
		te("bom2c02", "399021390d96"), te("bom2c02", "2a032880f30e0139faceb00c000067490d96"),
	}}
	got := map[string]int{}
	for _, c := range buildRelayConfigs(signaling.ParseRelayFromAck(&waBinary.Node{Tag: "offer", Content: []waBinary.Node{relay}}).Relays) {
		got[c.Name+" "+c.IP] = c.Port
	}
	if len(got) != 2 || got["fcmb3c02 125.214.161.34"] != 3480 || got["bom2c02 57.144.33.57"] != 3478 {
		t.Fatalf("got %v", got)
	}
}
