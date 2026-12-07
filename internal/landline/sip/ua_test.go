package sip

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const testPass = "s3cret-pass"

// fakePBX is a tiny Asterisk stand-in: it challenges REGISTER/INVITE with digest auth and lets tests script calls.
type fakePBX struct {
	t     *testing.T
	srv   *httptest.Server
	in    chan *Message
	mu    sync.Mutex
	conn  *Conn
	ready chan struct{}
	nonce string
	// challengeInvite: answer outbound INVITE without auth with 407.
	challengeInvite bool
}

func newFakePBX(t *testing.T) *fakePBX {
	p := &fakePBX{t: t, in: make(chan *Message, 64), ready: make(chan struct{}), nonce: "abc123", challengeInvite: true}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"sip"}})
		if err != nil {
			return
		}
		c := NewConn(ws)
		p.mu.Lock()
		p.conn = c
		p.mu.Unlock()
		for {
			m, err := c.Read(context.Background())
			if err != nil {
				return
			}
			if m.Method == "REGISTER" {
				p.onRegister(m)
				continue
			}
			p.in <- m
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *fakePBX) url() string { return "ws" + strings.TrimPrefix(p.srv.URL, "http") }

func (p *fakePBX) send(m *Message) {
	p.mu.Lock()
	c := p.conn
	p.mu.Unlock()
	if err := c.Send(context.Background(), m); err != nil {
		p.t.Errorf("pbx send: %v", err)
	}
}

func (p *fakePBX) expect(method string, code int) *Message {
	p.t.Helper()
	select {
	case m := <-p.in:
		if method != "" && m.Method != method {
			p.t.Fatalf("pbx expected %s, got %s %d", method, m.Method, m.StatusCode)
		}
		if code != 0 && m.StatusCode != code {
			p.t.Fatalf("pbx expected %d, got %s %d %s", code, m.Method, m.StatusCode, m.Reason)
		}
		return m
	case <-time.After(5 * time.Second):
		p.t.Fatalf("pbx timed out waiting for %s %d", method, code)
	}
	return nil
}

func md5hex(s string) string { h := md5.Sum([]byte(s)); return hex.EncodeToString(h[:]) }

// checkAuth verifies a digest Authorization header independently of digest.go.
func (p *fakePBX) checkAuth(m *Message, hdr string) bool {
	v := m.Get(hdr)
	if v == "" {
		return false
	}
	f := map[string]string{}
	for _, part := range splitParams(strings.TrimPrefix(v, "Digest ")) {
		k, val, _ := strings.Cut(part, "=")
		f[strings.TrimSpace(k)] = strings.Trim(val, `"`)
	}
	ha1 := md5hex(f["username"] + ":asterisk:" + testPass)
	ha2 := md5hex(m.Method + ":" + f["uri"])
	want := md5hex(ha1 + ":" + p.nonce + ":" + f["nc"] + ":" + f["cnonce"] + ":auth:" + ha2)
	return f["response"] == want && f["username"] == "1001" && f["uri"] == m.RequestURI
}

func (p *fakePBX) challenge(req *Message, code int) {
	reason, hdr := "Unauthorized", "WWW-Authenticate"
	if code == 407 {
		reason, hdr = "Proxy Authentication Required", "Proxy-Authenticate"
	}
	r := NewResponse(req, code, reason, "pbxtag")
	r.Add(hdr, fmt.Sprintf(`Digest realm="asterisk",nonce="%s",qop="auth",algorithm=MD5`, p.nonce))
	p.send(r)
}

func (p *fakePBX) onRegister(m *Message) {
	if !p.checkAuth(m, "Authorization") {
		p.challenge(m, 401)
		return
	}
	r := NewResponse(m, 200, "OK", "pbxtag")
	if m.Get("Expires") != "0" {
		r.Add("Contact", AddrURI(m.Get("Contact"))+";expires=120")
	}
	p.send(r)
	select {
	case <-p.ready:
	default:
		close(p.ready)
	}
}

func startUA(t *testing.T, p *fakePBX, onInvite func(*Call)) (*UA, chan RegState) {
	t.Helper()
	ua := NewUA(Config{WSSURL: p.url(), Domain: "pbx.test", Extension: "1001", Password: testPass, Register: true})
	states := make(chan RegState, 8)
	ua.OnRegState = func(s RegState) { states <- s }
	ua.OnInvite = onInvite
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { ua.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case s := <-states:
		if !s.Registered || s.Expires != 120 {
			t.Fatalf("registration state %+v", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not register")
	}
	return ua, states
}

func (p *fakePBX) invite(callID, sdp string) *Message {
	m := &Message{Method: "INVITE", RequestURI: "sip:1001@abc.invalid;transport=ws"}
	m.Add("Via", "SIP/2.0/WSS 124.43.80.117:8089;branch="+NewBranch())
	m.Add("Record-Route", "<sip:124.43.80.117:8089;transport=ws;lr>")
	m.Add("From", `"Customer" <sip:0771234567@pbx.test>;tag=caller1`)
	m.Add("To", "<sip:1001@pbx.test>")
	m.Add("P-Asserted-Identity", "<sip:+94771234567@pbx.test>")
	m.Add("Contact", "<sip:asterisk@124.43.80.117:8089;transport=ws>")
	m.Add("Call-ID", callID)
	m.Add("CSeq", "102 INVITE")
	m.Add("Content-Type", "application/sdp")
	m.Body = []byte(sdp)
	p.send(m)
	return m
}

func ackFor(inv, res *Message) *Message {
	a := &Message{Method: "ACK", RequestURI: "sip:1001@abc.invalid;transport=ws"}
	a.Add("Via", "SIP/2.0/WSS 124.43.80.117:8089;branch="+NewBranch())
	a.Add("From", inv.Get("From"))
	a.Add("To", res.Get("To"))
	a.Add("Call-ID", inv.Get("Call-ID"))
	a.Add("CSeq", "102 ACK")
	return a
}

func TestParseRoundTrip(t *testing.T) {
	raw := "INVITE sip:1001@x.invalid SIP/2.0\r\nv: SIP/2.0/WSS a;branch=z9hG4bK1, SIP/2.0/WSS b;branch=z9hG4bK2\r\n" +
		"f: <sip:a@b>;tag=1\r\nt: <sip:c@d>\r\ni: id1\r\nCSeq: 5 INVITE\r\nl: 3\r\n\r\nabcEXTRA"
	m, err := Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if m.Branch() != "z9hG4bK1" || len(m.GetAll("Via")) != 2 || string(m.Body) != "abc" || m.Get("Call-ID") != "id1" {
		t.Fatalf("parse: %+v", m)
	}
	if n, meth := m.CSeq(); n != 5 || meth != "INVITE" {
		t.Fatalf("cseq %d %s", n, meth)
	}
	m2, err := Parse(m.Bytes())
	if err != nil || string(m2.Body) != "abc" || m2.Get("From") != "<sip:a@b>;tag=1" {
		t.Fatalf("round trip: %v %+v", err, m2)
	}
	if _, err := Parse([]byte("garbage")); err == nil {
		t.Fatal("expected error")
	}
	if Param(`"A, B" <sip:x@y;transport=ws>;tag=9;expires=60`, "expires") != "60" {
		t.Fatal("param")
	}
}

func TestRegisterWithDigestAuth(t *testing.T) {
	p := newFakePBX(t)
	startUA(t, p, nil)
}

func TestRegisterWrongPasswordFails(t *testing.T) {
	p := newFakePBX(t)
	ua := NewUA(Config{WSSURL: p.url(), Domain: "pbx.test", Extension: "1001", Password: "wrong", Register: true})
	errs := make(chan RegState, 4)
	ua.OnRegState = func(s RegState) { errs <- s }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ua.Run(ctx)
	select {
	case s := <-errs:
		var es *ErrStatus
		if s.Registered || !errors.As(s.Err, &es) || es.Code != 401 {
			t.Fatalf("want 401 failure, got %+v", s)
		}
		if strings.Contains(fmt.Sprint(s.Err), "wrong") {
			t.Fatal("password leaked into error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no state")
	}
}

func TestInboundAnswerAndRemoteBye(t *testing.T) {
	p := newFakePBX(t)
	calls := make(chan *Call, 1)
	startUA(t, p, func(c *Call) {
		c.Ringing()
		if err := c.Answer(context.Background(), "v=0 answer"); err != nil {
			t.Errorf("answer: %v", err)
		}
		calls <- c
	})
	inv := p.invite("call-1", "v=0 offer")
	p.expect("", 100)
	p.expect("", 180)
	ok := p.expect("", 200)
	if string(ok.Body) != "v=0 answer" || Param(ok.Get("To"), "tag") == "" || ok.Get("Record-Route") == "" {
		t.Fatalf("bad 200: %s", ok.Bytes())
	}
	p.send(ackFor(inv, ok))
	c := <-calls
	if c.Caller != "+94771234567" || c.RemoteSDP != "v=0 offer" {
		t.Fatalf("caller=%q sdp=%q", c.Caller, c.RemoteSDP)
	}
	bye := &Message{Method: "BYE", RequestURI: "sip:1001@abc.invalid"}
	bye.Add("Via", "SIP/2.0/WSS 124.43.80.117:8089;branch="+NewBranch())
	bye.Add("From", inv.Get("From"))
	bye.Add("To", ok.Get("To"))
	bye.Add("Call-ID", "call-1")
	bye.Add("CSeq", "103 BYE")
	p.send(bye)
	p.expect("", 200)
	select {
	case <-c.Done():
		if c.EndReason() != "remote_bye" {
			t.Fatalf("reason %s", c.EndReason())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("call not ended")
	}
}

func TestInboundLocalHangupSendsBye(t *testing.T) {
	p := newFakePBX(t)
	calls := make(chan *Call, 1)
	startUA(t, p, func(c *Call) {
		_ = c.Answer(context.Background(), "v=0 answer")
		calls <- c
	})
	inv := p.invite("call-2", "v=0 offer")
	p.expect("", 100)
	ok := p.expect("", 200)
	p.send(ackFor(inv, ok))
	c := <-calls
	go c.Hangup()
	bye := p.expect("BYE", 0)
	if bye.RequestURI != "sip:asterisk@124.43.80.117:8089;transport=ws" || bye.Get("Route") == "" ||
		Param(bye.Get("From"), "tag") != Param(ok.Get("To"), "tag") || Param(bye.Get("To"), "tag") != "caller1" {
		t.Fatalf("bad BYE: %s", bye.Bytes())
	}
	p.send(NewResponse(bye, 200, "OK", ""))
	<-c.Done()
	if c.EndReason() != "local_bye" {
		t.Fatalf("reason %s", c.EndReason())
	}
}

func TestInboundBusy(t *testing.T) {
	p := newFakePBX(t)
	startUA(t, p, func(c *Call) { c.Reject(486, "Busy Here") })
	p.invite("call-3", "v=0")
	p.expect("", 100)
	p.expect("", 486)
}

func TestInboundRingNoAnswerThenCancel(t *testing.T) {
	p := newFakePBX(t)
	calls := make(chan *Call, 1)
	startUA(t, p, func(c *Call) { c.Ringing(); calls <- c })
	inv := p.invite("call-4", "v=0")
	p.expect("", 100)
	p.expect("", 180)
	c := <-calls
	cancel := &Message{Method: "CANCEL", RequestURI: inv.RequestURI}
	cancel.Add("Via", inv.GetAll("Via")[0])
	cancel.Add("From", inv.Get("From"))
	cancel.Add("To", inv.Get("To"))
	cancel.Add("Call-ID", "call-4")
	cancel.Add("CSeq", "102 CANCEL")
	p.send(cancel)
	r1 := p.expect("", 0)
	r2 := p.expect("", 0)
	codes := map[int]bool{r1.StatusCode: true, r2.StatusCode: true}
	if !codes[200] || !codes[487] {
		t.Fatalf("want 200 + 487, got %d %d", r1.StatusCode, r2.StatusCode)
	}
	<-c.Done()
	if c.EndReason() != "cancelled" {
		t.Fatalf("reason %s", c.EndReason())
	}
}

func TestOutboundWithProxyAuthAnswerAndHangup(t *testing.T) {
	p := newFakePBX(t)
	ua, _ := startUA(t, p, nil)
	type result struct {
		c   *Call
		err error
	}
	res := make(chan result, 1)
	var progress []int
	var pmu sync.Mutex
	go func() {
		c, err := ua.Invite(context.Background(), "sip:+94771234567@pbx.test", "v=0 offer", func(code int) {
			pmu.Lock()
			progress = append(progress, code)
			pmu.Unlock()
		})
		res <- result{c, err}
	}()
	inv1 := p.expect("INVITE", 0)
	p.challenge(inv1, 407)
	ack := p.expect("ACK", 0)
	if ack.Branch() != inv1.Branch() {
		t.Fatal("ACK for 407 must reuse the INVITE branch")
	}
	inv2 := p.expect("INVITE", 0)
	if !p.checkAuth(inv2, "Proxy-Authorization") {
		t.Fatalf("bad auth: %s", inv2.Get("Proxy-Authorization"))
	}
	n1, _ := inv1.CSeq()
	n2, _ := inv2.CSeq()
	if n2 != n1+1 || inv2.Get("Call-ID") != inv1.Get("Call-ID") {
		t.Fatal("re-INVITE must keep Call-ID and bump CSeq")
	}
	p.send(NewResponse(inv2, 180, "Ringing", "remote9"))
	ok := NewResponse(inv2, 200, "OK", "remote9")
	ok.Add("Contact", "<sip:+94771234567@124.43.80.117:8089;transport=ws>")
	ok.Body = []byte("v=0 answer")
	p.send(ok)
	ack2 := p.expect("ACK", 0)
	if ack2.Branch() == inv2.Branch() || ack2.RequestURI != "sip:+94771234567@124.43.80.117:8089;transport=ws" {
		t.Fatalf("bad 2xx ACK: %s", ack2.Bytes())
	}
	r := <-res
	if r.err != nil || r.c.RemoteSDP != "v=0 answer" {
		t.Fatalf("invite: %v", r.err)
	}
	pmu.Lock()
	if len(progress) != 1 || progress[0] != 180 {
		t.Fatalf("progress %v", progress)
	}
	pmu.Unlock()
	go r.c.Hangup()
	bye := p.expect("BYE", 0)
	if Param(bye.Get("To"), "tag") != "remote9" {
		t.Fatalf("bad BYE To: %s", bye.Get("To"))
	}
	p.send(NewResponse(bye, 200, "OK", ""))
	<-r.c.Done()
}

func TestOutboundBusy(t *testing.T) {
	p := newFakePBX(t)
	ua, _ := startUA(t, p, nil)
	errc := make(chan error, 1)
	go func() {
		_, err := ua.Invite(context.Background(), "sip:+94771234567@pbx.test", "v=0", nil)
		errc <- err
	}()
	inv := p.expect("INVITE", 0)
	p.send(NewResponse(inv, 486, "Busy Here", "r1"))
	p.expect("ACK", 0)
	var es *ErrStatus
	if err := <-errc; !errors.As(err, &es) || es.Code != 486 {
		t.Fatalf("want 486, got %v", err)
	}
	if ua.ActiveCalls() != 0 {
		t.Fatal("call leaked")
	}
}

func TestOutboundCancel(t *testing.T) {
	p := newFakePBX(t)
	ua, _ := startUA(t, p, nil)
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() {
		_, err := ua.Invite(ctx, "sip:+94771234567@pbx.test", "v=0", nil)
		errc <- err
	}()
	inv := p.expect("INVITE", 0)
	p.send(NewResponse(inv, 180, "Ringing", "r2"))
	time.Sleep(100 * time.Millisecond)
	cancel()
	c := p.expect("CANCEL", 0)
	if c.Branch() != inv.Branch() {
		t.Fatal("CANCEL must reuse the INVITE branch")
	}
	p.send(NewResponse(c, 200, "OK", "r2"))
	p.send(NewResponse(inv, 487, "Request Terminated", "r2"))
	p.expect("ACK", 0)
	var es *ErrStatus
	if err := <-errc; !errors.As(err, &es) || es.Code != 487 {
		t.Fatalf("want 487, got %v", err)
	}
}

func TestOptionsAnswered(t *testing.T) {
	p := newFakePBX(t)
	startUA(t, p, nil)
	o := &Message{Method: "OPTIONS", RequestURI: "sip:1001@abc.invalid"}
	o.Add("Via", "SIP/2.0/WSS 124.43.80.117:8089;branch="+NewBranch())
	o.Add("From", "<sip:asterisk@pbx.test>;tag=q")
	o.Add("To", "<sip:1001@pbx.test>")
	o.Add("Call-ID", "opt1")
	o.Add("CSeq", "1 OPTIONS")
	p.send(o)
	p.expect("", 200)
}

func TestDigestSHA256Preferred(t *testing.T) {
	r := &Message{StatusCode: 401}
	r.Add("WWW-Authenticate", `Digest realm="asterisk",nonce="n1",algorithm=MD5,qop="auth"`)
	r.Add("WWW-Authenticate", `Digest realm="asterisk",nonce="n2",algorithm=SHA-256,qop="auth"`)
	c, hdr, ok := PickChallenge(r)
	if !ok || c.Algorithm != "SHA-256" || hdr != "Authorization" {
		t.Fatalf("%+v %s %v", c, hdr, ok)
	}
	if !strings.Contains(c.Authorization("u", "p", "REGISTER", "sip:x", "cn", 1), "algorithm=SHA-256") {
		t.Fatal("sha256 auth")
	}
}
