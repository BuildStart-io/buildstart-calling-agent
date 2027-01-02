package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestProviderPrefs(t *testing.T) {
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	if got := js(providerPrefs("openai/gpt-6.1-terra", nil, false)); got != `{"allow_fallbacks":true,"data_collection":"deny","order":["google-vertex/global","azure","openai"]}` {
		t.Fatalf("terra = %s", got)
	}
	for _, m := range []string{"openai/gpt-6-luna", "openai/gpt-6.1-terra-mini", ""} { // unchanged for every other model
		for _, again := range []bool{false, true} {
			if got := js(providerPrefs(m, []string{"azure", "openai"}, again)); got != `{"data_collection":"deny","sort":"latency"}` {
				t.Fatalf("%q = %s", m, got)
			}
		}
	}
}

// firstAsked runs one question against a pretend OpenRouter and returns the provider each request asked for first. serve answers
// request n (from 0).
func firstAsked(t *testing.T, c llmConfig, serve func(n int, w http.ResponseWriter, r *http.Request)) ([]string, llmResult) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string
			Provider struct{ Order []string }
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		first := body.Model
		if len(body.Provider.Order) > 0 {
			first = body.Provider.Order[0]
		}
		mu.Lock()
		n := len(asked)
		asked = append(asked, first)
		mu.Unlock()
		serve(n, w, r)
	}))
	defer srv.Close()
	c.base, c.http = srv.URL, srv.Client()
	r := think(context.Background(), c, []map[string]any{{"role": "user", "content": "hi"}}, false, func(string) {})
	mu.Lock()
	defer mu.Unlock()
	return slices.Clone(asked), r
}

func say(w http.ResponseWriter, chunk string) {
	_, _ = io.WriteString(w, "data: "+chunk+"\n\ndata: [DONE]\n\n")
}

const (
	hello   = `{"provider":"Azure","choices":[{"delta":{"content":"Hello."}}]}`
	goodbye = `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"1","function":{"name":"end_call","arguments":"{}"}}]}}]}`
)

func TestSecondRequestGoesToAzure(t *testing.T) {
	terra := llmConfig{model: "openai/gpt-6.1-terra", spare: "openai/gpt-6-luna"}
	check := func(what string, got, want []string, r llmResult) {
		t.Helper()
		if !slices.Equal(got, want) || r.err != nil || r.text != "Hello." || r.tries != len(want) {
			t.Fatalf("%s: asked %v, want %v; answer %q, tries %d, err %v", what, got, want, r.text, r.tries, r.err)
		}
	}
	got, r := firstAsked(t, terra, func(_ int, w http.ResponseWriter, _ *http.Request) { say(w, hello) })
	check("quick", got, []string{"google-vertex/global"}, r)

	started := time.Now()
	got, r = firstAsked(t, terra, func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 0 { // never answers
			<-r.Context().Done()
			return
		}
		say(w, hello)
	})
	check("late", got, []string{"google-vertex/global", "azure"}, r)
	if d := time.Since(started); d < llmAskAgainAfter || d > llmAskAgainAfter+time.Second {
		t.Fatalf("asked again after %v", d)
	}

	got, r = firstAsked(t, terra, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n < 2 {
			http.Error(w, "busy", http.StatusTooManyRequests)
			return
		}
		say(w, hello)
	})
	check("failed twice", got, []string{"google-vertex/global", "azure", "openai/gpt-6-luna"}, r)

	stay := terra // a goodbye after an unclear answer is asked again where the prompt is remembered
	stay.stay = true
	got, r = firstAsked(t, stay, func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			say(w, goodbye)
			return
		}
		say(w, hello)
	})
	check("no goodbye", got, []string{"google-vertex/global", "google-vertex/global"}, r)
}
