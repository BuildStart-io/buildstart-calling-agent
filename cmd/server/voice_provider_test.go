package main

import (
	"strings"
	"testing"

	"wacalls/internal/agent"
)

// The Gemini prompt must stay byte-identical after splitting out the live-call-context block for ElevenLabs.
func TestCallPromptUnchangedBySplit(t *testing.T) {
	cfg := AgentConfigRow{BusinessPrompt: "BUSINESS PROMPT", Timezone: "Asia/Colombo"}
	g := &Session{platform: "global"}
	p := g.buildCallPrompt(cfg, "+94770000000", "inbound", "campaign X")
	if !strings.HasPrefix(p, "[LIVE CALL CONTEXT]\nCurrent local time: ") || !strings.HasSuffix(p, "[END LIVE CALL CONTEXT]\n\nBUSINESS PROMPT") ||
		!strings.Contains(p, "\nTimezone: Asia/Colombo\nDirection: inbound\nCustomer phone: +94770000000\nCall purpose / campaign context: campaign X\n") {
		t.Fatalf("global prompt changed:\n%s", p)
	}
	l := &Session{platform: "local"}
	if got := l.buildCallPrompt(cfg, "+9477", "inbound", ""); got != "BUSINESS PROMPT" {
		t.Fatalf("local platform prompt without context must be the business prompt, got %q", got)
	}
	lp := landlinePrompt(cfg, "+9477", "outbound", "")
	if !strings.HasPrefix(lp, "[LIVE CALL CONTEXT]\n") || !strings.Contains(lp, "\nChannel: landline telephone call (narrowband audio)\nDirection: outbound\nCustomer phone: +9477\n[END LIVE CALL CONTEXT]\n\nBUSINESS PROMPT") {
		t.Fatalf("landline prompt changed:\n%s", lp)
	}
	if ctx := landlineContext(cfg, "+9477", "outbound", ""); strings.Contains(ctx, "BUSINESS PROMPT") || !strings.HasSuffix(ctx, "[END LIVE CALL CONTEXT]\n\n") {
		t.Fatalf("landline context block = %q", ctx)
	}
}

// Configs without the elevenlabs: prefix (every global and wacaller agent) must stay on Gemini.
func TestOnlyElevenLabsPrefixSelectsElevenLabs(t *testing.T) {
	for _, v := range []string{"Aoede", "Leda", "", "models/gemini-3.1-flash-live-preview", "dialog-nipunika", "el:yasiru"} {
		if _, _, ok := agent.ParseElevenLabsVoiceModel(v); ok {
			t.Errorf("%q must not select ElevenLabs", v)
		}
	}
	if id, fb, ok := agent.ParseElevenLabsVoiceModel("elevenlabs:agent_1:Orus"); !ok || id != "agent_1" || fb != "Orus" {
		t.Fatal("elevenlabs voice model not parsed")
	}
}

func TestMidCallApologyLanguage(t *testing.T) {
	if a := midCallApology("හෙලෝ සර්"); !strings.ContainsRune(a, 'ස') {
		t.Errorf("Sinhala greeting should give a Sinhala apology, got %q", a)
	}
	if a := midCallApology("Hello"); !strings.HasPrefix(a, "Sorry") {
		t.Errorf("got %q", a)
	}
	if midCallContext("  ") != "" || !strings.Contains(midCallContext("Caller: hi"), "Caller: hi") {
		t.Error("midCallContext")
	}
}
