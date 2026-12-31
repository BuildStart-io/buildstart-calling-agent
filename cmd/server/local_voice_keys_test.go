package main

import "testing"

// Transcribing never falls back to the general Gemini key.
func TestTranscribingHasItsOwnKey(t *testing.T) {
	t.Setenv("ELEVENLABS_API_KEY", "e")
	t.Setenv("OPENROUTER_API_KEY", "o")
	t.Setenv("GEMINI_API_KEY", "general")
	t.Setenv("GEMINI_TRANSCRIBE_API_KEY", " paid\n")
	if _, _, k, ok := localVoiceKeys(); k != "paid" || !ok {
		t.Fatalf("got the wrong key, or ok = %v", ok)
	}
	t.Setenv("GEMINI_TRANSCRIBE_API_KEY", "")
	if _, _, k, ok := localVoiceKeys(); k != "" || ok {
		t.Fatalf("without its own key it must not start (ok = %v)", ok)
	}
}
