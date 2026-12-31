package agent

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// line is the first log line with this message.
func (l *logBuffer) line(msg string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range strings.Split(l.b.String(), "\n") {
		if strings.Contains(s, `msg="`+msg+`"`) {
			return s
		}
	}
	return ""
}

const quotaAnswer = `{"error":{"code":429,"message":"You exceeded your current quota, secret-key-123.","status":"RESOURCE_EXHAUSTED","details":[
	{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"m","quotaId":"PerMinute-FreeTier","quotaValue":"15"}]},
	{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"17s"}]}}`

// Every turn leaves a line that says who heard it and why the others didn't, without the key and without the caller's words.
func TestTranscriberLog(t *testing.T) {
	refuse := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(429)
		_, _ = io.WriteString(w, quotaAnswer)
	}))
	defer refuse.Close()
	const words = "හෙට එන්නම්"
	for name, x := range map[string]struct {
		live       string
		drop       bool
		clip       int
		refuseLive bool
		refuseClip bool
		want       map[string][]string
	}{
		"heard": {live: words, clip: 200, want: map[string][]string{
			"transcribe: live connected": {"conn=1", "model=gemini-transcribe-live-1"},
			"transcribe: turn":           {"level=INFO", "n=1", "result=heard", "by=live", "live=heard", "chars=10", "speech_ms="},
			"transcribe: call summary":   {"turns=1", "live_heard=1", "turns_heard=1"}}},
		"no text": {clip: 200, want: map[string][]string{
			"transcribe: turn":         {"result=heard", "by=backup", "live=no_text", "backup=heard", "backup_ms="},
			"transcribe: call summary": {"live_no_text=1", "backup_heard=1"}}},
		"lost": {drop: true, clip: 200, want: map[string][]string{
			"transcribe: live connection lost": {"level=WARN", "was_ready=true", "in_use=true", "high demand"},
			"transcribe: turn":                 {"by=backup", "live=lost", "high demand"},
			"transcribe: call summary":         {"connections_lost=1", "live_lost=1"}}},
		"live refused": {clip: 200, refuseLive: true, want: map[string][]string{
			"transcribe: live connection lost": {"was_ready=false", "429", "PerMinute-FreeTier = 15", "retry after 17s", "RESOURCE_EXHAUSTED"},
			"transcribe: turn":                 {"by=backup", "live=not_connected", "PerMinute-FreeTier"},
			"transcribe: call summary":         {"live_not_connected=1"}}},
		"both": {refuseClip: true, want: map[string][]string{
			"transcribe: backup request failed": {"level=WARN", "try=1", "HTTP 429", "PerMinute-FreeTier = 15"},
			"transcribe: turn":                  {"level=WARN", "result=failed", "by=nobody", "backup=refused", "second_try=no_text", "err="},
			"transcribe: call summary":          {"backup_refused=1", "backup_requests_failed=1", "turns_failed=1"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeChain(t)
			f.live = func(int, int) (string, bool) { return x.live, x.drop }
			f.clip = func(int) (int, string) { return x.clip, words }
			var out logBuffer
			c := newTestCall(t, f, func(o *CascadeOptions) {
				o.STTKey = "secret-key-123"
				if x.refuseLive {
					o.GeminiWSBase = "ws" + strings.TrimPrefix(refuse.URL, "http")
				}
				if x.refuseClip {
					o.GeminiHTTPBase = refuse.URL
				}
			})
			log := slog.New(slog.NewTextHandler(&out, nil))
			c.a.log, c.a.stt.log.log = log, log
			c.answer()
			c.talk(400)
			c.quiet(700)
			eventually(t, "the turn's line", func() bool { return out.line("transcribe: turn") != "" })
			c.a.Close()
			for msg, parts := range x.want {
				eventually(t, msg, func() bool { return out.line(msg) != "" })
				for _, p := range parts {
					if l := out.line(msg); !strings.Contains(l, p) {
						t.Errorf("%q is missing in: %s", p, l)
					}
				}
			}
			out.mu.Lock()
			defer out.mu.Unlock()
			for _, l := range strings.Split(out.b.String(), "\n") {
				if strings.Contains(l, "secret-key") || (strings.Contains(l, "transcribe:") && strings.Contains(l, "හෙට")) {
					t.Errorf("must not be logged: %s", l)
				}
			}
		})
	}
}
