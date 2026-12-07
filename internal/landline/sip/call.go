package sip

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// Call is one SIP dialog (inbound or outbound).
type Call struct {
	ua      *UA
	ID      string // Call-ID
	Inbound bool
	Caller  string // inbound: caller number from P-Asserted-Identity / From
	Dialed  string // number or extension that was called

	RemoteSDP string
	localSDP  string

	invite       *Message // inbound INVITE
	localTag     string
	remoteTag    string
	localURI     string // our From (outbound) / To (inbound) header value incl. tag
	remoteURI    string
	remoteTarget string
	routeSet     []string
	cseq         atomic.Uint32

	finalSent atomic.Bool // inbound: final response sent
	confirmed atomic.Bool // dialog established (ACK received / sent)
	ackOnce   sync.Once
	ackCh     chan struct{}

	endOnce   sync.Once
	done      chan struct{}
	endReason atomic.Value
}

// Done is closed when the call has ended for any reason.
func (c *Call) Done() <-chan struct{} { return c.done }

// EndReason is why the call ended: remote_bye, local_bye, cancelled, rejected, no_ack, error.
func (c *Call) EndReason() string {
	if v, ok := c.endReason.Load().(string); ok {
		return v
	}
	return ""
}

func (c *Call) end(reason string) {
	c.endOnce.Do(func() {
		c.endReason.Store(reason)
		close(c.done)
		c.ua.forget(c)
	})
}

func (c *Call) gotAck() {
	c.ackOnce.Do(func() { close(c.ackCh) })
}

// Ringing sends 180 Ringing (inbound only).
func (c *Call) Ringing() {
	if !c.Inbound || c.finalSent.Load() {
		return
	}
	r := NewResponse(c.invite, 180, "Ringing", c.localTag)
	r.Add("Contact", c.ua.contact())
	_ = c.ua.send(context.Background(), r)
}

// Reject sends a final error response (e.g. 486 Busy Here) and ends the call (inbound only).
func (c *Call) Reject(code int, reason string) {
	if !c.Inbound || !c.finalSent.CompareAndSwap(false, true) {
		return
	}
	_ = c.ua.send(context.Background(), NewResponse(c.invite, code, reason, c.localTag))
	c.end("rejected")
}

// Answer sends 200 OK with the SDP answer and waits for the ACK (retransmitting the 200 until it arrives).
func (c *Call) Answer(ctx context.Context, sdpAnswer string) error {
	if !c.Inbound {
		return fmt.Errorf("sip: answer on outbound call")
	}
	if !c.finalSent.CompareAndSwap(false, true) {
		return fmt.Errorf("sip: call already answered or rejected")
	}
	select {
	case <-c.done:
		return fmt.Errorf("sip: call ended before answer (%s)", c.EndReason())
	default:
	}
	c.localSDP = sdpAnswer
	ok := c.okResponse(c.invite, sdpAnswer)
	if err := c.ua.send(ctx, ok); err != nil {
		c.end("error")
		return err
	}
	interval := 500 * time.Millisecond
	deadline := time.NewTimer(32 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-c.ackCh:
			c.confirmed.Store(true)
			return nil
		case <-c.done:
			return fmt.Errorf("sip: call ended while waiting for ACK (%s)", c.EndReason())
		case <-deadline.C:
			c.sendBye()
			c.end("no_ack")
			return fmt.Errorf("sip: no ACK for 200 OK")
		case <-time.After(interval):
			_ = c.ua.send(ctx, ok)
			if interval < 4*time.Second {
				interval *= 2
			}
		}
	}
}

func (c *Call) okResponse(req *Message, sdp string) *Message {
	ok := NewResponse(req, 200, "OK", c.localTag)
	ok.Add("Contact", c.ua.contact())
	ok.Add("Allow", "INVITE,ACK,CANCEL,BYE,OPTIONS,INFO,NOTIFY")
	ok.Add("Supported", "outbound")
	ok.Add("User-Agent", c.ua.cfg.UserAgent)
	ok.Add("Content-Type", "application/sdp")
	ok.Body = []byte(sdp)
	return ok
}

// handleReInvite answers a mid-call INVITE with our current SDP (session timers, hold).
func (c *Call) handleReInvite(ctx context.Context, req *Message) {
	if c.localSDP == "" {
		_ = c.ua.send(ctx, NewResponse(req, 491, "Request Pending", ""))
		return
	}
	_ = c.ua.send(ctx, c.okResponse(req, c.localSDP))
}

func (c *Call) cancelled(ctx context.Context) {
	if c.finalSent.CompareAndSwap(false, true) {
		_ = c.ua.send(ctx, NewResponse(c.invite, 487, "Request Terminated", c.localTag))
	}
	c.end("cancelled")
}

// Hangup ends the call: BYE when established, 480 when an inbound call was never answered.
func (c *Call) Hangup() {
	select {
	case <-c.done:
		return
	default:
	}
	if c.Inbound && c.finalSent.CompareAndSwap(false, true) {
		_ = c.ua.send(context.Background(), NewResponse(c.invite, 480, "Temporarily Unavailable", c.localTag))
		c.end("rejected")
		return
	}
	c.sendBye()
	c.end("local_bye")
}

func (c *Call) inDialog(method string) *Message {
	m := &Message{Method: method, RequestURI: c.remoteTarget}
	m.Add("Via", c.ua.via(NewBranch()))
	m.Add("Max-Forwards", "70")
	for _, r := range c.routeSet {
		m.Add("Route", r)
	}
	if c.Inbound {
		m.Add("From", c.invite.Get("To")+";tag="+c.localTag)
		m.Add("To", c.invite.Get("From"))
	} else {
		m.Add("From", c.localURI)
		m.Add("To", c.remoteURI)
	}
	m.Add("Call-ID", c.ID)
	m.Add("User-Agent", c.ua.cfg.UserAgent)
	return m
}

func (c *Call) sendBye() {
	m := c.inDialog("BYE")
	m.Add("CSeq", fmt.Sprintf("%d BYE", c.cseq.Add(1)))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = c.ua.transaction(ctx, m, nil)
}

func (c *Call) sendAck2xx(inviteCSeq uint32) {
	m := c.inDialog("ACK")
	m.Add("CSeq", fmt.Sprintf("%d ACK", inviteCSeq))
	_ = c.ua.send(context.Background(), m)
}
