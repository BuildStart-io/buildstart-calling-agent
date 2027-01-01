package signaling

import (
	"testing"

	"go.mau.fi/whatsmeow/types"
)

func TestIncomingAnswerLooksLikeWhatsAppWeb(t *testing.T) {
	web, _ := types.ParseJID("123:15@lid")
	phone, _ := types.ParseJID("123@lid")
	a := BuildAcceptStanza("CID", web, web, false)
	a.Attrs["id"] = "X"
	if got, want := a.String(), `<call id="X" to="123:15@lid"><accept call-creator="123:15@lid" call-id="CID"><audio enc="opus" rate="16000"/><net medium="2"/><encopt keygen="2"/><capability ver="1">0105f709e0bb13</capability></accept></call>`; got != want {
		t.Errorf("accept\n got %s\nwant %s", got, want)
	}
	p := BuildIncomingPreacceptStanza("CID", web, web)
	p.Attrs["id"] = "X"
	if got, want := p.String(), `<call id="X" to="123:15@lid"><preaccept call-creator="123:15@lid" call-id="CID"><audio enc="opus" rate="16000"/><encopt keygen="2"/><capability ver="1">0105f709e0bb07</capability></preaccept></call>`; got != want {
		t.Errorf("preaccept\n got %s\nwant %s", got, want)
	}
	if CallerDevice(phone, web) != web || CallerDevice(web, web) != web || CallerDevice(phone, phone) != phone {
		t.Error("wrong caller device")
	}
	// The preaccept of calls we make stays as it was.
	o := BuildPreacceptStanza(web, "CID", phone)
	o.Attrs["id"] = "X"
	if got, want := o.String(), `<call id="X" to="123@lid"><preaccept call-creator="123@lid" call-id="CID"><audio enc="opus" rate="16000"/><net medium="3"/><capability ver="1">0105f709e0fa53</capability><encopt keygen="2"/></preaccept></call>`; got != want {
		t.Errorf("outgoing preaccept\n got %s\nwant %s", got, want)
	}
}
