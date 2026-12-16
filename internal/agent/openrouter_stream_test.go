package agent

import (
	"encoding/json"
	"testing"
)

func TestProviderPrefs(t *testing.T) {
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	if got := js(providerPrefs("openai/gpt-6.1-terra")); got != `{"allow_fallbacks":true,"data_collection":"deny","order":["google-vertex/global","azure","openai"]}` {
		t.Fatalf("terra = %s", got)
	}
	for _, m := range []string{"openai/gpt-6-luna", "openai/gpt-6.1-terra-mini", ""} { // unchanged for every other model
		if got := js(providerPrefs(m)); got != `{"data_collection":"deny","sort":"latency"}` {
			t.Fatalf("%q = %s", m, got)
		}
	}
}
