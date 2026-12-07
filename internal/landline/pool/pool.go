// Package pool holds the small, separately tested pieces of the landline call path:
// call capacity (per line and server-wide), SIP result mapping, Sri Lankan number handling and the call watchdog.
package pool

import (
	"regexp"
	"strings"
	"sync"
	"time"
)

// Capacity counts landline calls in progress, per line and in total, under one mutex (§7.2 item 3, D25).
// It never applies to WhatsApp calls.
type Capacity struct {
	mu     sync.Mutex
	total  int
	max    int
	byLine map[string]int
}

// NewCapacity limits the whole server to maxTotal concurrent landline calls (<=0 means 10).
func NewCapacity(maxTotal int) *Capacity {
	if maxTotal <= 0 {
		maxTotal = 10
	}
	return &Capacity{max: maxTotal, byLine: map[string]int{}}
}

// Refusal reasons from Acquire.
const (
	LineFull   = "line_full"
	ServerFull = "server_full"
)

// Acquire reserves a call slot on a line that allows lineMax calls at once. The returned release is
// idempotent. On refusal it returns nil and the reason.
func (c *Capacity) Acquire(lineID string, lineMax int) (release func(), reason string) {
	if lineMax <= 0 {
		lineMax = 1
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byLine[lineID] >= lineMax {
		return nil, LineFull
	}
	if c.total >= c.max {
		return nil, ServerFull
	}
	c.byLine[lineID]++
	c.total++
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.total--
			if c.byLine[lineID]--; c.byLine[lineID] <= 0 {
				delete(c.byLine, lineID)
			}
		})
	}, ""
}

// InUse reports calls in progress on one line ("" = all lines).
func (c *Capacity) InUse(lineID string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	if lineID == "" {
		return c.total
	}
	return c.byLine[lineID]
}

// OutcomeForSIP maps a final SIP failure code of an outbound INVITE to a campaign outcome (§7.2 item 4).
func OutcomeForSIP(code int) string {
	switch code {
	case 486, 600:
		return "busy"
	case 408, 480, 487:
		return "no_answer"
	case 404, 484, 604:
		return "invalid_number"
	case 403, 603:
		return "rejected"
	}
	return "failed"
}

var slE164 = regexp.MustCompile(`^\+94\d{9}$`)

// IsSriLankan reports whether phone is a Sri Lankan E.164 number (+94 and 9 digits), the only numbers landline may dial (D21).
func IsSriLankan(phone string) bool { return slE164.MatchString(phone) }

// NormalizeCaller turns a caller number from SIP (0XXXXXXXXX, 94XXXXXXXXX, +94XXXXXXXXX, 0094…) into E.164 when it is
// Sri Lankan; anything else (short codes, extensions, withheld) is returned with only digits and a leading + kept.
func NormalizeCaller(raw string) string {
	raw = strings.TrimSpace(raw)
	plus := strings.HasPrefix(raw, "+")
	var b strings.Builder
	for _, r := range raw {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	d := b.String()
	switch {
	case plus && strings.HasPrefix(d, "94") && len(d) == 11:
		return "+" + d
	case strings.HasPrefix(d, "0094") && len(d) == 13:
		return "+" + d[2:]
	case strings.HasPrefix(d, "94") && len(d) == 11:
		return "+" + d
	case strings.HasPrefix(d, "0") && len(d) == 10:
		return "+94" + d[1:]
	case d == "":
		return ""
	case plus:
		return "+" + d
	}
	return d
}

// Watch blocks until the call ends and returns why (§7.2 item 7):
//   - remote: the call's Done channel closed (remoteReason() gives the SIP reason)
//   - failed: the media layer reported a failure
//   - "max_duration" after maxDur (<=0 = no limit)
//   - "media_lost" when no RTP has arrived for mediaTimeout
//   - "hangup" when stop is closed (e.g. the agent ended the call)
//
// hangup is called for every reason except a remote end.
func Watch(done <-chan struct{}, remoteReason func() string, failed <-chan string, stop <-chan struct{},
	maxDur, mediaTimeout time.Duration, sinceLastRTP func() time.Duration, hangup func(), tick time.Duration) string {
	if tick <= 0 {
		tick = time.Second
	}
	var maxC <-chan time.Time
	if maxDur > 0 {
		t := time.NewTimer(maxDur)
		defer t.Stop()
		maxC = t.C
	}
	watch := time.NewTicker(tick)
	defer watch.Stop()
	end := func(r string) string {
		hangup()
		return r
	}
	for {
		select {
		case <-done:
			return remoteReason()
		case r := <-failed:
			return end(r)
		case <-stop:
			return end("hangup")
		case <-maxC:
			return end("max_duration")
		case <-watch.C:
			if mediaTimeout > 0 && sinceLastRTP() > mediaTimeout {
				return end("media_lost")
			}
		}
	}
}
