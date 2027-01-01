package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The recording of an agent without any WhatsApp session opens with the global key only.
func TestAgentRecordingWithoutSession(t *testing.T) {
	const agent, call = "11111111-2222-3333-4444-555555555555", "2FD5ED6A5F3555BAFF0788F0F3DB8860"
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/call-recordings-private/"+agent+"/"+call+".wav" {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<?xml version="1.0"?><Error><Code>NoSuchKey</Code><Message>none</Message></Error>`))
			return
		}
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Last-Modified", "Fri, 01 Jan 2027 19:28:11 GMT")
		w.Header().Set("Content-Length", "8")
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte("RIFFwave"))
		}
	}))
	defer store.Close()
	t.Setenv("MINIO_ENDPOINT", strings.TrimPrefix(store.URL, "http://"))
	t.Setenv("MINIO_ACCESS_KEY", "k")
	t.Setenv("MINIO_SECRET_KEY", "s")
	t.Setenv("MINIO_USE_SSL", "false")
	t.Setenv("MINIO_GLOBAL_BUCKET", "")
	t.Setenv("MINIO_PRESIGN_ENDPOINT", "storage.example.test")
	h := newMockHTTPServer(t).routes()
	path := "/api/v1/agents/" + agent + "/calls/" + call + "/recording"

	if w := doReq(h, "GET", path, "test-global-secret", ""); w.Code != http.StatusOK || w.Body.String() != "RIFFwave" {
		t.Fatalf("audio: %d %q", w.Code, w.Body.String())
	}
	if w := doReq(h, "GET", path+"?presign=1", "test-global-secret", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "storage.example.test") {
		t.Fatalf("link: %d %s", w.Code, w.Body.String())
	}
	missing := strings.Replace(path, call, "00000000000000000000000000000000", 1)
	for _, p := range []string{missing, missing + "?presign=1"} {
		if w := doReq(h, "GET", p, "test-global-secret", ""); w.Code != http.StatusNotFound {
			t.Fatalf("missing file: %d", w.Code)
		}
	}
	if w := doReq(h, "GET", path, "test-local-secret", ""); w.Code != http.StatusNotFound {
		t.Fatalf("local key: %d", w.Code)
	}
	if w := doReq(h, "GET", path, "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("no key: %d", w.Code)
	}
	if w := doReq(h, "GET", "/api/v1/agents/landline/calls/"+call+"/recording", "test-global-secret", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad agent id: %d", w.Code)
	}
}
