package sip

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Config is one PBX extension. Password is held in memory only and never logged.
type Config struct {
	WSSURL    string // wss://pbx01.cloudtelecom.lk:8089/ws
	Domain    string // pbx01.cloudtelecom.lk
	Extension string // also the auth username
	Password  string
	UserAgent string
	Expires   int // REGISTER expiry in seconds (default 300)
	Register  bool
	Log       *slog.Logger
	// Trace, if set, sees every message sent ("out") or received ("in"). For debugging only; the
	// UA never passes the password, but Authorization headers carry digest responses.
	Trace func(dir string, m *Message)
}

// RegState is the registration status reported to the caller.
type RegState struct {
	Registered bool
	Err        error
	Expires    int
}

// UA is a single-extension SIP user agent over WSS.
type UA struct {
	cfg  Config
	log  *slog.Logger
	host string // our RFC 7118 "invalid" host

	mu      sync.Mutex
	conn    *Conn
	pending map[string]chan *Message // client transactions: branch|method
	calls   map[string]*Call         // by Call-ID

	regCallID string
	regTag    string
	regCSeq   atomic.Uint32
	nc        atomic.Uint32

	// OnInvite is called (in its own goroutine) for each new inbound call. The handler must
	// eventually call Ringing/Answer/Reject; the call is rejected with 480 if it returns without answering.
	OnInvite func(c *Call)
	// OnRegState reports registration changes.
	OnRegState func(RegState)
}

// ErrStatus is a final non-2xx SIP response to a request we sent.
type ErrStatus struct {
	Code   int
	Reason string
}

func (e *ErrStatus) Error() string { return fmt.Sprintf("sip: %d %s", e.Code, e.Reason) }

var errNoConn = errors.New("sip: not connected")

// NewUA creates a user agent; call Run to connect.
func NewUA(cfg Config) *UA {
	if cfg.Expires <= 0 {
		cfg.Expires = 300
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "BuildStart-Landline/1.0"
	}
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	return &UA{
		cfg:       cfg,
		log:       log.With("component", "landline_sip", "ext", cfg.Extension),
		host:      randHex(6) + ".invalid",
		pending:   map[string]chan *Message{},
		calls:     map[string]*Call{},
		regCallID: NewCallID(),
		regTag:    NewTag(),
	}
}

func (u *UA) safe(where string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			u.log.Error("landline panic recovered", "where", where, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		}
	}()
	fn()
}

func (u *UA) reportReg(s RegState) {
	if u.OnRegState != nil {
		u.safe("OnRegState", func() { u.OnRegState(s) })
	}
}

// Run connects, registers and keeps the connection alive until ctx is cancelled. It reconnects with backoff.
func (u *UA) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		started := time.Now()
		err := u.session(ctx)
		if ctx.Err() != nil {
			return
		}
		u.reportReg(RegState{Err: err})
		u.log.Warn("landline connection ended; reconnecting", "err", err, "backoff", backoff.String())
		if time.Since(started) > time.Minute {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}

func (u *UA) session(ctx context.Context) error {
	conn, err := Dial(ctx, u.cfg.WSSURL)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	u.mu.Lock()
	u.conn = conn
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		if u.conn == conn {
			u.conn = nil
		}
		for k, ch := range u.pending { // fail in-flight transactions
			close(ch)
			delete(u.pending, k)
		}
		u.mu.Unlock()
		_ = conn.Close()
	}()

	readErr := make(chan error, 1)
	go u.safe("readLoop", func() { readErr <- u.readLoop(sctx, conn) })

	refresh := time.NewTimer(time.Hour)
	defer refresh.Stop()
	if u.cfg.Register {
		exp, err := u.register(sctx, u.cfg.Expires)
		if err != nil {
			return fmt.Errorf("register: %w", err)
		}
		u.reportReg(RegState{Registered: true, Expires: exp})
		refresh.Reset(time.Duration(exp) * time.Second * 8 / 10)
	}
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			if u.cfg.Register {
				uctx, c2 := context.WithTimeout(context.Background(), 3*time.Second)
				_, _ = u.register(uctx, 0)
				c2()
			}
			return ctx.Err()
		case err := <-readErr:
			return fmt.Errorf("read: %w", err)
		case <-ping.C:
			if err := conn.Ping(sctx); err != nil {
				return fmt.Errorf("ping: %w", err)
			}
		case <-refresh.C:
			exp, err := u.register(sctx, u.cfg.Expires)
			if err != nil {
				return fmt.Errorf("re-register: %w", err)
			}
			u.reportReg(RegState{Registered: true, Expires: exp})
			refresh.Reset(time.Duration(exp) * time.Second * 8 / 10)
		}
	}
}

func (u *UA) readLoop(ctx context.Context, conn *Conn) error {
	for {
		m, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		if u.cfg.Trace != nil {
			u.safe("trace", func() { u.cfg.Trace("in", m) })
		}
		if m.IsRequest() {
			go u.safe("handleRequest", func() { u.handleRequest(ctx, m) })
			continue
		}
		_, method := m.CSeq()
		key := m.Branch() + "|" + method
		u.mu.Lock()
		ch := u.pending[key]
		u.mu.Unlock()
		if ch != nil {
			select {
			case ch <- m:
			default:
			}
		}
	}
}

func (u *UA) send(ctx context.Context, m *Message) error {
	u.mu.Lock()
	c := u.conn
	u.mu.Unlock()
	if c == nil {
		return errNoConn
	}
	if u.cfg.Trace != nil {
		u.safe("trace", func() { u.cfg.Trace("out", m) })
	}
	return c.Send(ctx, m)
}

func (u *UA) aor() string { return "sip:" + u.cfg.Extension + "@" + u.cfg.Domain }

func (u *UA) contact() string {
	return fmt.Sprintf("<sip:%s@%s;transport=ws>", u.cfg.Extension, u.host)
}

func (u *UA) via(branch string) string {
	return fmt.Sprintf("SIP/2.0/WSS %s;branch=%s;rport", u.host, branch)
}

// transaction sends req and waits for the final response; provisional responses go to onProv.
func (u *UA) transaction(ctx context.Context, req *Message, onProv func(*Message)) (*Message, error) {
	branch := req.Branch()
	key := branch + "|" + req.Method
	ch := make(chan *Message, 16)
	u.mu.Lock()
	u.pending[key] = ch
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		if u.pending[key] == ch {
			delete(u.pending, key)
		}
		u.mu.Unlock()
	}()
	if err := u.send(ctx, req); err != nil {
		return nil, err
	}
	timeout := time.NewTimer(32 * time.Second) // Timer B / F
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			return nil, &ErrStatus{Code: 408, Reason: "Request Timeout"}
		case res, ok := <-ch:
			if !ok {
				return nil, errNoConn
			}
			if res.StatusCode < 200 {
				if onProv != nil && res.StatusCode > 100 {
					onProv(res)
				}
				if req.Method == "INVITE" { // INVITE: no Timer B after a provisional; ringing can last long
					timeout.Reset(5 * time.Minute)
				}
				continue
			}
			return res, nil
		}
	}
}

// withAuth runs a transaction and answers one 401/407 challenge. build must return a fresh request each time.
func (u *UA) withAuth(ctx context.Context, build func(cseq uint32, auth [2]string) *Message, nextCSeq func() uint32, onProv func(*Message)) (*Message, *Message, error) {
	req := build(nextCSeq(), [2]string{})
	res, err := u.transaction(ctx, req, onProv)
	if err != nil {
		return req, nil, err
	}
	if res.StatusCode != 401 && res.StatusCode != 407 {
		return req, res, nil
	}
	if req.Method == "INVITE" {
		u.ackNon2xx(ctx, req, res)
	}
	ch, hdr, ok := PickChallenge(res)
	if !ok {
		return req, res, &ErrStatus{res.StatusCode, "unsupported digest challenge"}
	}
	uri := req.RequestURI
	authVal := ch.Authorization(u.cfg.Extension, u.cfg.Password, req.Method, uri, randHex(8), u.nc.Add(1))
	req = build(nextCSeq(), [2]string{hdr, authVal})
	res, err = u.transaction(ctx, req, onProv)
	return req, res, err
}

func (u *UA) register(ctx context.Context, expires int) (int, error) {
	build := func(cseq uint32, auth [2]string) *Message {
		m := &Message{Method: "REGISTER", RequestURI: "sip:" + u.cfg.Domain}
		m.Add("Via", u.via(NewBranch()))
		m.Add("Max-Forwards", "70")
		m.Add("From", "<"+u.aor()+">;tag="+u.regTag)
		m.Add("To", "<"+u.aor()+">")
		m.Add("Call-ID", u.regCallID)
		m.Add("CSeq", fmt.Sprintf("%d REGISTER", cseq))
		m.Add("Contact", u.contact()+";expires="+strconv.Itoa(expires))
		m.Add("Expires", strconv.Itoa(expires))
		m.Add("Allow", "INVITE,ACK,CANCEL,BYE,OPTIONS,INFO,NOTIFY")
		m.Add("User-Agent", u.cfg.UserAgent)
		if auth[0] != "" {
			m.Add(auth[0], auth[1])
		}
		return m
	}
	_, res, err := u.withAuth(ctx, build, func() uint32 { return u.regCSeq.Add(1) }, nil)
	if err != nil {
		return 0, err
	}
	if res.StatusCode/100 != 2 {
		return 0, &ErrStatus{res.StatusCode, res.Reason}
	}
	if expires == 0 {
		return 0, nil
	}
	granted := expires
	for _, c := range res.GetAll("Contact") {
		if strings.Contains(c, u.host) {
			if v, err := strconv.Atoi(Param(c, "expires")); err == nil && v > 0 {
				granted = v
			}
		}
	}
	if granted == expires {
		if v, err := strconv.Atoi(res.Get("Expires")); err == nil && v > 0 {
			granted = v
		}
	}
	if granted < 30 {
		granted = 30
	}
	return granted, nil
}

// ackNon2xx sends the ACK for a non-2xx final response to an INVITE (same branch, RFC 3261 §17.1.1.3).
func (u *UA) ackNon2xx(ctx context.Context, inv, res *Message) {
	ack := &Message{Method: "ACK", RequestURI: inv.RequestURI}
	ack.Add("Via", inv.GetAll("Via")[0])
	ack.Add("Max-Forwards", "70")
	ack.Add("From", inv.Get("From"))
	ack.Add("To", res.Get("To"))
	ack.Add("Call-ID", inv.Get("Call-ID"))
	n, _ := inv.CSeq()
	ack.Add("CSeq", fmt.Sprintf("%d ACK", n))
	for _, r := range inv.GetAll("Route") {
		ack.Add("Route", r)
	}
	_ = u.send(ctx, ack)
}

func (u *UA) handleRequest(ctx context.Context, req *Message) {
	callID := req.Get("Call-ID")
	u.mu.Lock()
	c := u.calls[callID]
	u.mu.Unlock()
	switch req.Method {
	case "INVITE":
		if c != nil { // re-INVITE (session refresh / hold): keep the current media and answer with our SDP
			c.handleReInvite(ctx, req)
			return
		}
		u.handleInvite(ctx, req)
	case "ACK":
		if c != nil {
			c.gotAck()
		}
	case "CANCEL":
		if c == nil || !c.Inbound {
			_ = u.send(ctx, NewResponse(req, 481, "Call/Transaction Does Not Exist", ""))
			return
		}
		_ = u.send(ctx, NewResponse(req, 200, "OK", c.localTag))
		c.cancelled(ctx)
	case "BYE":
		if c == nil {
			_ = u.send(ctx, NewResponse(req, 481, "Call/Transaction Does Not Exist", ""))
			return
		}
		_ = u.send(ctx, NewResponse(req, 200, "OK", ""))
		c.end("remote_bye")
	case "OPTIONS":
		r := NewResponse(req, 200, "OK", NewTag())
		r.Add("Allow", "INVITE,ACK,CANCEL,BYE,OPTIONS,INFO,NOTIFY")
		_ = u.send(ctx, r)
	case "INFO", "NOTIFY", "UPDATE":
		_ = u.send(ctx, NewResponse(req, 200, "OK", ""))
	default:
		_ = u.send(ctx, NewResponse(req, 501, "Not Implemented", NewTag()))
	}
}

func (u *UA) handleInvite(ctx context.Context, req *Message) {
	c := &Call{
		ua: u, ID: req.Get("Call-ID"), Inbound: true, invite: req,
		RemoteSDP: string(req.Body), localTag: NewTag(),
		remoteTag:    Param(req.Get("From"), "tag"),
		remoteURI:    req.Get("From"),
		remoteTarget: AddrURI(firstOr(req.GetAll("Contact"), req.Get("From"))),
		routeSet:     req.GetAll("Record-Route"),
		Caller:       callerNumber(req),
		Dialed:       URIUser(AddrURI(req.Get("To"))),
		done:         make(chan struct{}),
		ackCh:        make(chan struct{}),
	}
	c.localURI = req.Get("To")
	c.cseq.Store(1000)
	u.mu.Lock()
	u.calls[c.ID] = c
	u.mu.Unlock()
	_ = u.send(ctx, NewResponse(req, 100, "Trying", ""))
	if u.OnInvite == nil {
		c.Reject(480, "Temporarily Unavailable")
		return
	}
	u.OnInvite(c)
}

func firstOr(list []string, def string) string {
	if len(list) > 0 {
		return list[0]
	}
	return def
}

func callerNumber(req *Message) string {
	for _, h := range []string{"P-Asserted-Identity", "From"} {
		if v := req.Get(h); v != "" {
			if user := URIUser(AddrURI(v)); user != "" {
				return user
			}
		}
	}
	return ""
}

// Invite places an outbound call to target (a full SIP URI) with an SDP offer. It returns once the call is
// answered (with the remote SDP), rejected (ErrStatus) or ctx is cancelled (CANCEL is sent).
func (u *UA) Invite(ctx context.Context, target, sdpOffer string, onProgress func(code int)) (*Call, error) {
	c := &Call{
		ua: u, ID: NewCallID(), localTag: NewTag(), done: make(chan struct{}), ackCh: make(chan struct{}),
		localURI: "<" + u.aor() + ">", remoteURI: "<" + target + ">", remoteTarget: target, Dialed: URIUser(target),
	}
	c.localURI += ";tag=" + c.localTag
	c.cseq.Store(0)
	u.mu.Lock()
	u.calls[c.ID] = c
	u.mu.Unlock()
	var invMu sync.Mutex
	var lastInv *Message
	build := func(cseq uint32, auth [2]string) *Message {
		m := &Message{Method: "INVITE", RequestURI: target}
		m.Add("Via", u.via(NewBranch()))
		m.Add("Max-Forwards", "70")
		m.Add("From", c.localURI)
		m.Add("To", c.remoteURI)
		m.Add("Call-ID", c.ID)
		m.Add("CSeq", fmt.Sprintf("%d INVITE", cseq))
		m.Add("Contact", u.contact())
		m.Add("Allow", "INVITE,ACK,CANCEL,BYE,OPTIONS,INFO,NOTIFY")
		m.Add("Supported", "outbound")
		m.Add("User-Agent", u.cfg.UserAgent)
		m.Add("Content-Type", "application/sdp")
		if auth[0] != "" {
			m.Add(auth[0], auth[1])
		}
		m.Body = []byte(sdpOffer)
		invMu.Lock()
		lastInv = m
		invMu.Unlock()
		return m
	}
	// CANCEL when ctx ends before a final response.
	stopCancel := make(chan struct{})
	defer close(stopCancel)
	go u.safe("inviteCancel", func() {
		select {
		case <-stopCancel:
		case <-ctx.Done():
			invMu.Lock()
			inv := lastInv
			invMu.Unlock()
			if inv != nil {
				cctx, cc := context.WithTimeout(context.Background(), 5*time.Second)
				defer cc()
				_ = u.sendCancel(cctx, inv)
			}
		}
	})
	onProv := func(m *Message) {
		if onProgress != nil {
			onProgress(m.StatusCode)
		}
	}
	// Transactions run on a background ctx so the final response (487 after our CANCEL) is still received.
	tctx, tcancel := context.WithCancel(context.Background())
	defer tcancel()
	go func() {
		select {
		case <-stopCancel:
		case <-ctx.Done():
			select {
			case <-stopCancel:
			case <-time.After(10 * time.Second):
				tcancel()
			}
		}
	}()
	inv, res, err := u.withAuth(tctx, build, func() uint32 { return c.cseq.Add(1) }, onProv)
	if err != nil {
		c.end("error")
		return nil, err
	}
	if res.StatusCode >= 300 {
		u.ackNon2xx(tctx, inv, res)
		c.end("rejected")
		return nil, &ErrStatus{res.StatusCode, res.Reason}
	}
	c.remoteTag = Param(res.Get("To"), "tag")
	c.remoteURI = res.Get("To")
	if ct := res.GetAll("Contact"); len(ct) > 0 {
		c.remoteTarget = AddrURI(ct[0])
	}
	rr := res.GetAll("Record-Route")
	for i := len(rr) - 1; i >= 0; i-- { // UAC route set is Record-Route reversed
		c.routeSet = append(c.routeSet, rr[i])
	}
	c.RemoteSDP = string(res.Body)
	n, _ := inv.CSeq()
	c.sendAck2xx(n)
	c.confirmed.Store(true)
	if ctx.Err() != nil { // answered just as we gave up: hang up straight away
		c.Hangup()
		return nil, ctx.Err()
	}
	return c, nil
}

func (u *UA) sendCancel(ctx context.Context, inv *Message) error {
	m := &Message{Method: "CANCEL", RequestURI: inv.RequestURI}
	m.Add("Via", inv.GetAll("Via")[0])
	m.Add("Max-Forwards", "70")
	m.Add("From", inv.Get("From"))
	m.Add("To", inv.Get("To"))
	m.Add("Call-ID", inv.Get("Call-ID"))
	n, _ := inv.CSeq()
	m.Add("CSeq", fmt.Sprintf("%d CANCEL", n))
	_, err := u.transaction(ctx, m, nil)
	return err
}

func (u *UA) forget(c *Call) {
	u.mu.Lock()
	if u.calls[c.ID] == c {
		delete(u.calls, c.ID)
	}
	u.mu.Unlock()
}

// ActiveCalls is the number of calls known to the UA (any state).
func (u *UA) ActiveCalls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.calls)
}
