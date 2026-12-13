package agent

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestParseCascadeVoiceModel(t *testing.T) {
	c, ok := ParseCascadeVoiceModel(`eltts:{"voice_id":"v","speed":1.1,"barge_in_ms":400,"stability":0.3,"fallback":"Zephyr","llm":"x/y"}`)
	if !ok || c.VoiceID != "v" || c.Speed != 1.1 || c.BargeInMs != 400 || c.Stability != 0.3 || c.Fallback != "Zephyr" || c.LLM != "x/y" {
		t.Fatalf("%+v", c)
	}
	if c.TTSModel != "eleven_v4_turbo" || c.STTModel != "gemini-transcribe-live-1" || len(c.STTLangs) != 2 || c.EndSilenceMs != 600 || c.SpeculativeMs != 300 ||
		c.MinSpeechMs != 200 || c.BargeInLevel != 15 || c.TurnTimeoutS != 7 || c.Similarity != 0.75 || c.Thinking != "none" {
		t.Fatalf("defaults = %+v", c)
	}
	if c, _ = ParseCascadeVoiceModel(`eltts:{"voice_id":"v","speed":9,"speculative_ms":900,"end_silence_ms":500}`); c.Speed != cascadeMaxSpeed || c.SpeculativeMs != 500 {
		t.Fatalf("limits = %+v", c)
	}
	for _, v := range []string{"", "Aoede", "eltts:", "eltts:{}", "eltts:{bad", "elevenlabs:a:b"} {
		if _, ok := ParseCascadeVoiceModel(v); ok {
			t.Errorf("%q accepted", v)
		}
	}
}

func TestSpeechCleaner(t *testing.T) {
	for in, want := range map[string]string{
		"[pleased] නියමයි සර්!":               "නියමයි සර්!",
		"ඔව් සර් [understanding] මට තේරෙනවා.": "ඔව් සර් මට තේරෙනවා.",
		"**හරි**, 😊 මෙන්න:\n- එක\n- දෙක":      "හරි, මෙන්න: - එක - දෙක",
		"No tags here.": "No tags here.",
		"...":           "",
		"එක ಅදැනගත්තොත් ok é": "එක දැනගත්තොත් ok é",
		"[laughs softly]": "",
		"a [b c d e f g h i j k l m n o p q r s t u v w x y z is not a tag": "a [b c d e f g h i j k l m n o p q r s t u v w x y z is not a tag",
	} {
		for _, size := range []int{1, 3, 1000} { // however the text is cut up
			var c speechCleaner
			var out strings.Builder
			rs := []rune(in)
			for i := 0; i < len(rs); i += size {
				out.WriteString(c.Push(string(rs[i:min(len(rs), i+size)])))
			}
			out.WriteString(c.Flush())
			got := strings.Join(strings.Fields(out.String()), " ")
			if got != want {
				t.Errorf("%q in pieces of %d → %q, want %q", in, size, got, want)
			}
		}
	}
}

func TestSpeechLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"හරි Sir, WhatsApp number එක දෙන්න": "si", "சரி, WhatsApp number சொல்லுங்க": "ta", "Yes, that is fine.": "en", "123 …": "",
	} {
		if got := speechLanguage(in); got != want {
			t.Errorf("%q → %q, want %q", in, got, want)
		}
	}
}

func detectorRun(d *turnDetector, speaking bool, agent float64, parts ...float64) (ev []turnEvent, at []int) {
	k := 0
	for i := 0; i+1 < len(parts); i += 2 { // level, ms
		for n := 0; n < int(parts[i+1])/frameMs; n++ {
			k++
			if e := d.push(parts[i], agent, speaking); e != turnNone {
				ev, at = append(ev, e), append(at, k*frameMs)
			}
		}
	}
	return
}

func TestTurnDetector(t *testing.T) {
	c := CascadeConfig{}
	c.applyDefaults()
	same := func(got []turnEvent, want ...turnEvent) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}
	if ev, at := detectorRun(newTurnDetector(c), false, 0, 0, 200, 2000, 500, 0, 1000); !same(ev, turnStart, turnEarly, turnEnd) || at[0] != 400 || at[1] != 1000 || at[2] != 1300 {
		t.Fatalf("plain turn: %v %v", ev, at)
	}
	if ev, _ := detectorRun(newTurnDetector(c), false, 0, 2000, 160, 0, 1000); len(ev) != 0 {
		t.Fatalf("a 160 ms knock is not a turn: %v", ev)
	}
	if ev, _ := detectorRun(newTurnDetector(c), false, 0, 2000, 120, 0, 80, 2000, 120, 0, 700); !same(ev, turnStart, turnEarly, turnEnd) {
		t.Fatalf("a short dip inside a word: %v", ev)
	}
	if ev, _ := detectorRun(newTurnDetector(c), false, 0, 2000, 300, 0, 400, 2000, 300, 0, 700); !same(ev, turnStart, turnEarly, turnResume, turnEarly, turnEnd) {
		t.Fatalf("going on after a pause: %v", ev)
	}
	if ev, _ := detectorRun(newTurnDetector(c), false, 0, 2000, 300, 0, 400, 2000, 40, 0, 700); !same(ev, turnStart, turnEarly, turnEnd) {
		t.Fatalf("a click after the turn must not reopen it: %v", ev)
	}
	// While the agent speaks: 300 ms are needed, and at least 15% of her level.
	if ev, at := detectorRun(newTurnDetector(c), true, 4000, 2000, 400); !same(ev, turnStart) || at[0] != 300 {
		t.Fatalf("barge-in: %v %v", ev, at)
	}
	if ev, _ := detectorRun(newTurnDetector(c), true, 4000, 500, 1000); len(ev) != 0 {
		t.Fatalf("echo below 15%%: %v", ev)
	}
	// Constant noise still ends after 30 s.
	if ev, at := detectorRun(newTurnDetector(c), false, 0, 2000, 30600); len(ev) < 3 || ev[1] != turnEarly || ev[2] != turnEnd || at[1] != 30000 {
		t.Fatalf("endless noise: %v %v", ev, at)
	}
}

func TestCutAtWord(t *testing.T) {
	for _, c := range []struct {
		n    int
		want string
	}{{0, ""}, {2, ""}, {7, "one …"}, {8, "one two …"}, {99, "one two three"}} {
		if got := cutAtWord("one two three", c.n); got != c.want {
			t.Errorf("%d → %q, want %q", c.n, got, c.want)
		}
	}
}

func TestRedactErr(t *testing.T) {
	if s := redactErr(errors.New(`Get "https://x/y?key=SECRET&a=b": EOF`)); strings.Contains(s, "SECRET") || !strings.Contains(s, "a=b") {
		t.Fatal(s)
	}
}

func TestSpokenLineHeard(t *testing.T) {
	l := &spokenLine{text: strings.Repeat("අ", 100), fed: 50000, waiting: 50000, allMade: true}
	if n, all := l.heard(1, 0); n != 50 || all {
		t.Fatal(n, all)
	}
	if n, all := (&spokenLine{text: "abc", fed: 10, allMade: true}).heard(1, 0); n != 3 || !all {
		t.Fatal(n, all)
	}
	if n, all := (&spokenLine{text: strings.Repeat("a", 100), fed: 32000}).heard(1.1, 16000); n != 15 || all { // 1 s heard, still being made
		t.Fatal(n, all)
	}
}

func TestToolsAskForWordsFirst(t *testing.T) {
	out := llmTools([]ToolDeclaration{
		{Name: "check_availability", Description: "d", Parameters: json.RawMessage(`{"type":"object","properties":{"date":{"type":"string"}},"required":["date"]}`)},
		{Name: "end_call", Parameters: json.RawMessage(`{"type":"object","properties":{}}`)}, {Name: "x"},
	})
	for i, want := range []string{`"required":["aloud","date"]`, `"required":["aloud"]`, `"required":["aloud"]`} {
		p := string(out[i]["function"].(map[string]any)["parameters"].(json.RawMessage))
		if !json.Valid([]byte(p)) || !strings.Contains(p, want) || !strings.Contains(p, `"properties":{"aloud":{`) || !strings.Contains(p, `"type":"object"`) {
			t.Errorf("%d: %s", i, p)
		}
	}
	if p := string(out[0]["function"].(map[string]any)["parameters"].(json.RawMessage)); !strings.Contains(p, `"date":{"type":"string"}`) {
		t.Error(p)
	}
	for in, want := range map[string]string{`{"aloud":"හරි"`: "හරි", `{"aloud":"හ`: "", `{"say":"හරි`: "", `{"say":"හරි"`: "හරි", `{ "say" : "a \"b\" \\"`: `a "b" \`, `{"name":"k","say":"x"}`: ""} {
		if got, ok := saidIn(in); got != want || ok != (want != "") {
			t.Errorf("%s → %q %v", in, got, ok)
		}
	}
}

func TestSaidGoodbye(t *testing.T) {
	for text, want := range map[string]bool{
		"හරි, කතා කළාට ස්තූතියි. සුබ දවසක්.": true, "ස්තූතියි කසුන්, සුබ හවසක්! ": true, "Thanks, have a nice day!": true, "හරි. සුබ සන්ධ්\u200dයාවක්!": true, "හරි. සුබ සැන්දෑවක්.": true, "நன்றி, வணக்கம்.": true,
		"ආයුබෝවන්, මොකක්ද ඕනේ?": false, "வணக்கம், தமிழில் பேசுகிறேன்.": false, "සුබ දවසක්! තව මොනවාහරි ඕනෙද?": false, "Goodbye messages are included.": false, "": false,
	} {
		if saidGoodbye(text) != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
}

func TestLooksMisheard(t *testing.T) {
	msg := func(role, text string) map[string]any { return map[string]any{"role": role, "content": text} }
	tool := func(name, say string) []map[string]any {
		return []map[string]any{
			{"role": "assistant", "content": "", "tool_calls": []map[string]any{{"id": "1", "type": "function", "function": map[string]any{"name": name, "arguments": `{"say":"` + say + `"}`}}}},
			{"role": "tool", "tool_call_id": "1", "content": "{}"},
		}
	}
	start := []map[string]any{msg("system", "prompt"), msg("user", "[LIVE CALL CONTEXT]"), msg("assistant", "හෙලෝ!"), msg("user", "ඔව්")}
	q := msg("assistant", "හරි. Messages විතරද, calls එනවද?")
	for _, c := range []struct {
		name string
		add  []map[string]any
		want bool
	}{
		{"odd answer", []map[string]any{q, msg("user", "දැන්ම එනවා.")}, true},
		{"short yes", []map[string]any{q, msg("user", "හරි හරි")}, true},
		{"thanks", []map[string]any{q, msg("user", "හරි ස්තූතියි")}, false},
		{"hanging up", []map[string]any{q, msg("user", "මම තියන්නම්")}, false},
		{"not interested", []map[string]any{q, msg("user", "එපා")}, false},
		{"tamil thanks", []map[string]any{q, msg("user", "சரி நன்றி")}, false},
		{"english no", []map[string]any{q, msg("user", "no")}, false},
		{"long odd answer", []map[string]any{q, msg("user", "විනාඩි දෙක තුනක් තමයි ඉතින් බූන්දි ටික දාන්න නිකන්නේ අර.")}, true},
		{"long goodbye", []map[string]any{q, msg("user", "හරි මට මේ ගැන පොඩ්ඩක් බලලා තමයි කියන්න වෙන්නේ, ස්තූතියි")}, false},
		{"will tell you", []map[string]any{q, msg("user", "හරි මම මේ ගැන ගෙදර අයත් එක්ක බලලා කියන්නම්")}, false},
		{"will call you", []map[string]any{q, msg("user", "okay I'll call you when I decide about it")}, false},
		{"half a sentence over her", []map[string]any{msg("assistant", "Messages සහ calls …"), msg("user", "මුලින්ම")}, true},
		{"okay then over her", []map[string]any{msg("assistant", "අපේ team එකෙන් …"), msg("user", "හරි එහෙනම්")}, false},
		{"no question", []map[string]any{msg("assistant", "හරි, හෙට කතා කරමු."), msg("user", "හරි")}, false},
		{"anything else", []map[string]any{msg("assistant", "හරි. තව මොනවාහරි දැනගන්න ඕනෙද?"), msg("user", "හරි")}, false},
		{"question inside a tool", append(tool("capture_lead", "කීයක් එනවද?"), msg("user", "එනවා")), true},
		{"callback arranged", append(tool("schedule_callback", "හරි."), q, msg("user", "හරි")), false},
		{"interrupted", []map[string]any{msg("assistant", "Messages විතරද …"), msg("user", "හරි")}, false},
		{"note after the question", []map[string]any{q, msg("system", "cue"), msg("user", "හරි")}, false},
		{"silence", []map[string]any{q, msg("system", "cue")}, false},
		{"nothing said yet", nil, false},
	} {
		if got := looksMisheard(append(append([]map[string]any(nil), start...), c.add...)); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if looksMisheard(nil) || looksMisheard(start[:2]) || looksMisheard([]map[string]any{msg("user", "x")}) {
		t.Error("empty history")
	}
}

func TestCallerWords(t *testing.T) {
	for in, want := range map[string][2]bool{ // only listening, unfinished
		"ඔව්.": {true, false}, "හරි හරි": {true, false}, "හ්ම්": {true, false}, "Ok": {true, false}, "Okay, yeah.": {true, false}, "ඔව් මිස්": {true, false},
		"ஆமா": {true, false}, "மேடம் சரி": {true, false},
		"මගේ": {true, true}, "ඔව් මේකේ": {true, true}, "මුලින්ම": {true, true}, "අ,": {true, true},
		"නෑ": {false, false}, "හලෝ": {false, false}, "ගාණ": {false, false}, "සිංහල": {false, false}, "මැසේජ්": {false, false}, "එපා": {false, false}, "Stop": {false, false},
		"හරි එහෙනම්": {false, true}, "හරි ස්තූතියි": {false, false}, "මට ගාණ කියන්න": {false, false}, "මට ගාණ කියන්න හැබැයි": {false, true},
		"ගාණ කීයද, එතකොට": {false, true}, "මොකක්ද මේ?": {false, false}, "": {false, false}, "...": {false, false}, "ඔව් ඔව් ඔව් ඔව් ඔව් ඔව්": {false, false},
		"I want, uh": {false, true}, "ඔව්, ඒක තමයි.": {false, false}, "WhatsApp": {false, false},
	} {
		if a, b := justListening(in), unfinished(in); a != want[0] || b != want[1] {
			t.Errorf("%q → %v %v, want %v", in, a, b, want)
		}
	}
	q := "ඒ ගැන පොඩි follow-up එකක් දෙන්න තමයි මම call කළේ. මේ වෙලාවේ විනාඩි දෙකක් කතා කරන්න පුළුවන්ද?"
	for _, c := range []struct {
		line  string
		heard int
		want  bool
	}{{q, 20, false}, {q, 80, true}, {"හරි. දවසකට calls කීයක් විතර එනවද?", 15, false}, {"මම details එවන්නම්.", 10, false}, {"ඔයාට ඕනේ නම් demo එකක් දාන්නද?", 8, true}} {
		if got := yesWouldAnswer(c.line, c.heard); got != c.want {
			t.Errorf("%q at %d → %v", c.line, c.heard, got)
		}
	}
}

func TestSpokenPunctuationAndEndings(t *testing.T) {
	for in, want := range map[string]string{
		"මම කෝල් කළේ—කියන්නකෝ, මොකක්ද?":      "මම කෝල් කළේ, කියන්නකෝ, මොකක්ද?",
		"ඔව් පුළුවන්; ඔයාට ඕනෙද?":            "ඔව් පුළුවන්. ඔයාට ඕනෙද?",
		"messagesවලට සහ callsවලටත් reply":    "messages වලට සහ calls වලටත් reply",
		"Customersලා customerට customerගෙන්": "Customers ලා customer ට customer ගෙන්",
		"callsත් messagesත් packageත්":       "callsත් messagesත් packageත්",
		"bookingsත් demoත්":                  "bookings වලත් demo එකත්",
		"call එක WhatsApp එකෙන්":             "call එක WhatsApp එකෙන්",
		"24/7 COD, follow-up එකක්":           "24/7 COD, follow-up එකක්",
	} {
		for _, size := range []int{1, 4, 1000} {
			var c speechCleaner
			var out strings.Builder
			rs := []rune(in)
			for i := 0; i < len(rs); i += size {
				out.WriteString(c.Push(string(rs[i:min(len(rs), i+size)])))
			}
			out.WriteString(c.Flush())
			if got := strings.Join(strings.Fields(out.String()), " "); got != want {
				t.Errorf("%q in pieces of %d → %q, want %q", in, size, got, want)
			}
		}
	}
	if got := cleanSpeech("a — b"); got != "a b" {
		t.Errorf("%q", got)
	}
}

// The detector waits for the words, and a little longer in an unfinished sentence, but never more than 400 ms.
func TestTurnDetectorGivesTime(t *testing.T) {
	for _, set := range []func(*turnDetector){func(d *turnDetector) { d.pending = true }, func(d *turnDetector) { d.goesOn = true }} {
		c := CascadeConfig{}
		c.applyDefaults()
		d := newTurnDetector(c)
		detectorRun(d, false, 0, 2000, 400, 0, 300)
		set(d)
		if ev, at := detectorRun(d, false, 0, 0, 1000); len(ev) != 1 || ev[0] != turnEnd || at[0] != 700 {
			t.Fatalf("end: %v %v", ev, at)
		}
		if d.pending || d.goesOn {
			t.Fatal("not reset")
		}
	}
	c := CascadeConfig{}
	c.applyDefaults()
	d := newTurnDetector(c)
	detectorRun(d, false, 0, 2000, 400, 0, 300)
	d.pending = true
	detectorRun(d, false, 0, 0, 440)
	d.pending = false // the words are known and complete
	if ev, at := detectorRun(d, false, 0, 0, 100); len(ev) != 1 || at[0] != 20 {
		t.Fatalf("end: %v %v", ev, at)
	}
}

func TestLastPhrase(t *testing.T) {
	tone := func(ms int, v float32) []float32 {
		p := make([]float32, ms*16)
		for i := range p {
			p[i] = v * float32(1-2*(i%2))
		}
		return p
	}
	join := func(ps ...[]float32) (out []float32) {
		for _, p := range ps {
			out = append(out, p...)
		}
		return
	}
	if got := len(lastPhrase(join(tone(2000, .2), tone(200, .001), tone(700, .2)))) / 16; got != 740 {
		t.Errorf("after the pause: %d ms", got)
	}
	if got := len(lastPhrase(join(tone(2000, .2), tone(200, .001), tone(700, .2), tone(100, 0), tone(500, .2)))) / 16; got != 1340 {
		t.Errorf("a gap between two words is not the start of a phrase: %d ms", got)
	}
	if got := len(lastPhrase(tone(3000, .2))) / 16; got != 3000 {
		t.Errorf("no pause since the line began: %d ms", got)
	}
	if got := len(lastPhrase(join(tone(5000, .2), tone(100, 0), tone(500, .2)))) / 16; got != 540 {
		t.Errorf("the line began long ago: %d ms", got)
	}
	if got := lastPhrase(tone(6000, .2)); got != nil {
		t.Errorf("nowhere to start: %d ms", len(got)/16)
	}
	if got := len(lastPhrase(join(tone(2000, .2), tone(300, 0)))) / 16; got > 80 {
		t.Errorf("cut in a pause: %d ms", got)
	}
	if lastPhrase(nil) != nil || lastPhrase(tone(10, .2)) != nil {
		t.Error("nothing played")
	}
}

func TestAddressNote(t *testing.T) {
	for in, want := range map[string]string{
		"හෙලෝ, Good morning Sir... මම Hasini.": `called them Sir.`, "Hello ma'am, this is Hasini": `called them Ma'am.`, "හෙලෝ සර්, මම Hasini": `called them Sir.`,
		"ආයුබෝවන් මැඩම්": `called them Ma'am.`, "Hello Sir/Madam": "", "Hello, how can I help?": "", "අපේ සර්විස් එක": "", "Siri here": "", "": "",
	} {
		if got := addressNote(in); (got == "") != (want == "") || !strings.Contains(got, want) {
			t.Errorf("%q → %q", in, got)
		}
	}
}

func TestMissedCue(t *testing.T) {
	if missedCue("") != "" || missedCue("හරිද?") != "" {
		t.Error("nothing worth saying")
	}
	if got := missedCue(strings.Repeat("අ", 1000)); !strings.Contains(got, "did not hear") || runeCount(got) > 900 {
		t.Errorf("%d", runeCount(got))
	}
}
