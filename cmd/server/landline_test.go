package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"wacalls/internal/agent"
	"wacalls/internal/landline/manager"
)

const llAgent = "33333333-3333-3333-3333-333333333333"
const llLine = "44444444-4444-4444-4444-444444444444"

func doReq(h http.Handler, method, path, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if key != "" {
		req.Header.Set("X-Api-Key", key)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// §7.6 rule 3: with LANDLINE_ENABLED unset/false nothing starts and the routes do not exist.
func TestLandlineFlagOffParity(t *testing.T) {
	for _, v := range []string{"", "false", "0"} {
		t.Setenv("LANDLINE_ENABLED", v)
		srv := newMockHTTPServer(t)
		g0 := runtime.NumGoroutine()
		if ls := srv.startLandline(context.Background()); ls != nil || srv.landline != nil {
			t.Fatalf("LANDLINE_ENABLED=%q started landline", v)
		}
		time.Sleep(50 * time.Millisecond)
		if g1 := runtime.NumGoroutine(); g1 > g0 {
			t.Fatalf("LANDLINE_ENABLED=%q: goroutines %d -> %d", v, g0, g1)
		}
		h := srv.routes()
		for _, p := range []string{"/api/v1/landline/status", "/api/v1/landline/calls", "/api/v1/landline/reload"} {
			method := "GET"
			if !strings.HasSuffix(p, "status") {
				method = "POST"
			}
			if w := doReq(h, method, p, "test-global-secret", "{}"); w.Code != http.StatusNotFound {
				t.Fatalf("flag off: %s %s = %d, want 404", method, p, w.Code)
			}
		}
		if w := doReq(h, "GET", "/api/v1/health", "", ""); w.Code != http.StatusOK {
			t.Fatalf("health changed: %d", w.Code)
		}
	}
}

func TestLandlineFlagOn(t *testing.T) {
	const secret = "engine-test-secret"
	fetched := make(chan manager.FetchRequest, 20)
	pbx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/functions/v1/engine-landline" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		sig := r.Header.Get("X-Engine-Signature")
		parts := strings.SplitN(sig, ",", 2)
		ts := strings.TrimPrefix(parts[0], "t=")
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(ts + "." + string(body)))
		if len(parts) != 2 || strings.TrimPrefix(parts[1], "v1=") != hex.EncodeToString(mac.Sum(nil)) {
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		var fr manager.FetchRequest
		_ = json.Unmarshal(body, &fr)
		fetched <- fr
		_ = json.NewEncoder(w).Encode(map[string]any{"enabled": true,
			"settings": map[string]any{"wss_url": "ws://127.0.0.1:1/ws", "sip_domain": "pbx.test", "ice_servers": []any{map[string]any{"urls": "stun:stun.test:3478"}}},
			"lines": []any{map[string]any{"id": llLine, "workspace_id": "w", "agent_id": llAgent, "extension": "ext1", "auth_username": "ext1",
				"password": "very-secret-pass", "caller_id": "0117000000", "max_calls": 2, "inbound_enabled": true, "outbound_enabled": true,
				"accepting": false, "blocked_reason": "quota_blocked", "max_call_seconds": 0}}})
	}))
	defer pbx.Close()
	t.Setenv("LANDLINE_ENABLED", "true")
	t.Setenv("PLATFORM_GLOBAL_WEBHOOK_URL", pbx.URL+"/functions/v1/engine-webhook")
	t.Setenv("PLATFORM_GLOBAL_WEBHOOK_SECRET", secret)
	t.Setenv("LANDLINE_CONFIG_URL", "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := newMockHTTPServer(t)
	if srv.startLandline(ctx) == nil {
		t.Fatal("landline did not start")
	}
	select {
	case <-fetched:
	case <-time.After(5 * time.Second):
		t.Fatal("no signed config fetch")
	}
	h := srv.routes()
	var st map[string]any
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := doReq(h, "GET", "/api/v1/landline/status", "test-global-secret", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		if strings.Contains(w.Body.String(), "very-secret-pass") || strings.Contains(w.Body.String(), "password") {
			t.Fatal("status leaks the SIP password")
		}
		_ = json.Unmarshal(w.Body.Bytes(), &st)
		if lines, _ := st["lines"].([]any); len(lines) == 1 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if lines, _ := st["lines"].([]any); len(lines) != 1 {
		t.Fatalf("line not loaded: %v", st)
	}

	// Platform isolation: the local key never sees landline routes.
	if w := doReq(h, "GET", "/api/v1/landline/status", "test-local-secret", ""); w.Code != http.StatusNotFound {
		t.Fatalf("local key got %d", w.Code)
	}
	if w := doReq(h, "GET", "/api/v1/landline/status", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("no key got %d", w.Code)
	}
	// Only Sri Lankan numbers.
	w := doReq(h, "POST", "/api/v1/landline/calls", "test-global-secret", `{"agent_id":"`+llAgent+`","phone":"+447700900123"}`)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_phone") {
		t.Fatalf("non +94 number: %d %s", w.Code, w.Body.String())
	}
	// Unknown agent.
	w = doReq(h, "POST", "/api/v1/landline/calls", "test-global-secret", `{"agent_id":"55555555-5555-5555-5555-555555555555","phone":"+94769652770"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown agent: %d", w.Code)
	}
	// Line not accepting (minutes used up): refused, with the reason.
	w = doReq(h, "POST", "/api/v1/landline/calls", "test-global-secret", `{"agent_id":"`+llAgent+`","phone":"+94769652770"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "quota_blocked") {
		t.Fatalf("blocked line: %d %s", w.Code, w.Body.String())
	}
	// Reload triggers a fetch that reports line status.
	if w := doReq(h, "POST", "/api/v1/landline/reload", "test-global-secret", ""); w.Code != http.StatusAccepted {
		t.Fatalf("reload %d", w.Code)
	}
	select {
	case fr := <-fetched:
		if len(fr.Status) != 1 || fr.Status[0].ID != llLine {
			t.Fatalf("status not reported: %+v", fr.Status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reload did not refetch")
	}
	// Bad recording ids are rejected before touching storage.
	if w := doReq(h, "GET", "/api/v1/landline/calls/../../x/recording?agent_id="+llAgent, "test-global-secret", ""); w.Code == http.StatusOK {
		t.Fatal("path traversal accepted")
	}
	if w := doReq(h, "GET", "/api/v1/landline/calls/ll_zz/recording?agent_id="+llAgent, "test-global-secret", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad call id: %d", w.Code)
	}
}

func TestLandlineHelpers(t *testing.T) {
	if got := landlineMaxSeconds(0, 0, 0, 0); got != landlineDefaultMaxSec {
		t.Fatalf("default %d", got)
	}
	if got := landlineMaxSeconds(600, 900, 125, 60); got != 125 {
		t.Fatalf("remaining minutes must cap the call: %d", got)
	}
	if got := landlineMaxSeconds(0, 900, 0, 10); got != 600 {
		t.Fatalf("settings cap: %d", got)
	}
	s := manager.Settings{SIPDomain: "pbx01.cloudtelecom.lk", DialFormat: "plus"}
	if u := landlineDialURI("+94769652770", s); u != "sip:+94769652770@pbx01.cloudtelecom.lk" {
		t.Fatal(u)
	}
	s.DialFormat = "plain"
	if u := landlineDialURI("+94769652770", s); u != "sip:94769652770@pbx01.cloudtelecom.lk" {
		t.Fatal(u)
	}
	s.DialFormat = "national"
	if u := landlineDialURI("+94769652770", s); u != "sip:0769652770@pbx01.cloudtelecom.lk" {
		t.Fatal(u)
	}
	if !landlineCallIDRe.MatchString(newLandlineCallID()) {
		t.Fatal("call id format")
	}
	c := &landlineCall{}
	for _, m := range []agent.TranscriptMessage{{Role: "assistant", Text: "ආයුබෝවන්! "}, {Role: "assistant", Text: "මම උදව් කරන්නම්."},
		{Role: "user", Text: " Hello"}, {Role: "system", Text: "x"}, {Role: "user", Text: " there"}, {Role: "assistant", Text: "Hi"}} {
		c.addTranscript(m)
	}
	tr, _ := c.results()
	if len(tr) != 3 || tr[0].Text != "ආයුබෝවන්! මම උදව් කරන්නම්." || tr[1].Text != "Hello there" {
		t.Fatalf("transcript merge: %+v", tr)
	}
	if !strings.Contains(landlinePrompt(AgentConfigRow{BusinessPrompt: "BP", Timezone: "Asia/Colombo"}, "+94769652770", "inbound", "ctx"), "Channel: landline") {
		t.Fatal("prompt")
	}
	var b bytes.Buffer
	_ = json.NewEncoder(&b).Encode(c.base())
	if !strings.Contains(b.String(), `"channel":"landline"`) {
		t.Fatal("events must carry channel=landline")
	}
}
