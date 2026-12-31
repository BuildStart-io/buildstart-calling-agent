package main

import (
	"io"
	"log/slog"
	"strings"
	"testing"

	"wacalls/internal/agent"
	"wacalls/internal/ambience"
	"wacalls/internal/landline/audio"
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

// Only "eltts:" configs (written for local agents) get the local voice. Every global and wacaller agent stays on Gemini, and
// its own voice name is used unchanged.
func TestOnlyLocalConfigsLeaveGemini(t *testing.T) {
	for _, v := range []string{"Aoede", "Leda", "", "models/gemini-3.1-flash-live-preview", "dialog-nipunika", "el:hasini", "eltts", "eltts:", "eltts:{}", "elevenlabs:agent_1:Orus:1.5"} {
		if _, ok := agent.ParseCascadeVoiceModel(v); ok {
			t.Errorf("%q must not select the local voice", v)
		}
	}
	for _, v := range []string{"Aoede", "Leda", "", "models/gemini-3.1-flash-live-preview", "dialog-nipunika", "el:hasini"} {
		if _, ok := agent.CascadeFallbackVoice(v); ok {
			t.Errorf("%q: the Gemini voice name must be used as it is", v)
		}
	}
	if v, ok := agent.CascadeFallbackVoice("elevenlabs:agent_1:Zephyr:1.1"); !ok || v != "Zephyr" {
		t.Errorf("old config must give its fallback voice, got %q %v", v, ok)
	}
}

// createCall picks the agent type from the config alone.
func TestCreateCallVoice(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "g")
	local := `eltts:{"voice_id":"v1","fallback":"Zephyr","speed":1.1}`
	for _, c := range []struct {
		model, el, or, stt string
		cascade            bool
	}{
		{"Aoede", "e", "o", "t", false}, {"", "e", "o", "t", false}, {"elevenlabs:agent_1:Zephyr", "e", "o", "t", false},
		{local, "e", "o", "t", true}, {local, "", "o", "t", false}, {local, "e", "", "t", false}, {local, "e", "o", "", false},
	} {
		t.Setenv("ELEVENLABS_API_KEY", c.el)
		t.Setenv("OPENROUTER_API_KEY", c.or)
		t.Setenv("GEMINI_TRANSCRIBE_API_KEY", c.stt)
		lc := &landlineCall{log: slog.New(slog.NewTextHandler(io.Discard, nil)), direction: "outbound", phone: "+9477"}
		va := lc.buildAgent(AgentConfigRow{VoiceModel: c.model, BusinessPrompt: "P"}, landlineCallOptions{}, 300)
		if _, got := va.(*agent.CascadeAgent); got != c.cascade {
			t.Errorf("%q el=%q or=%q stt=%q: local voice = %v, want %v", c.model, c.el, c.or, c.stt, got, c.cascade)
		}
		va.Close()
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

// Only a config with office_sound asks for it; the older configs of every agent don't.
func TestOfficeSound(t *testing.T) {
	for v, want := range map[string]bool{`eltts:{"voice_id":"v1"}`: false, `eltts:{"voice_id":"v1","office_sound":true}`: true, "Aoede": false} {
		if c, _ := agent.ParseCascadeVoiceModel(v); c.OfficeSound != want {
			t.Errorf("%s: %v", v, c.OfficeSound)
		}
	}

	quiet := make([]int16, 160) // a quiet caller, below what the guard lets through while she talks
	for i := range quiet {
		quiet[i] = int16(400 * (1 - 2*(i%2)))
	}
	level := func(office *ambience.Bed) (out float64, heard bool) {
		play, echo := audio.NewPlayout(30), &audio.EchoGuard{}
		for range 150 { // 3 s, she is silent
			out = max(out, audio.FrameRMS(lineFrame(play, echo, office)))
		}
		return out, audio.FrameRMS(echo.Near(quiet)) > 0
	}
	if out, heard := level(nil); out != 0 || !heard {
		t.Errorf("without the office sound: level %v, caller heard %v", out, heard)
	}
	if out, heard := level(ambience.New(8000)); out < 100 || !heard {
		t.Errorf("with the office sound: level %v, caller heard %v", out, heard)
	}
}
