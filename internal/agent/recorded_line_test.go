package agent

import (
	"strings"
	"testing"
	"time"
)

func TestStartsWithDontKnow(t *testing.T) {
	for text, want := range map[string]struct {
		rest  string // after the sentence; "-" when it isn't there
		maybe bool
	}{
		dontKnowLine: {"", false},
		"මට ඒක මේ වෙලාවේ හරියටම කියන්න අමාරුයි, මම team එකත් එක්ක කතා කරලා ඔයාට call back කරන්නම්. Delivery තියෙනවා.": {"Delivery තියෙනවා.", false},
		"සර්, මට ඒක මේ වෙලාවේ හරියටම කියන්න අමාරුයි. මම Team එකත් එක්ක කතා කරලා සර්ට call back කරන්නම්":               {"", false},
		"Ma'am, මට ඒක මේ වෙලාවේ හරියටම කියන්න අමාරුයි. මම team එකත් එක්ක කතා කරලා Ma'am ට call back කරන්නම්.":         {"", false},
		"Sir, ": {"-", true}, "මට ඒක ": {"-", true}, strings.TrimSuffix(dontKnowLine, "කරන්නම්."): {"-", true}, "": {"-", true},
		"Sir, ඒක හොඳයි": {"-", false}, "හරි Sir, ": {"-", false}, "මට තේරුණා.": {"-", false},
		"Sir, මට ඒක මේ වෙලාවේ කියන්න බැහැ.": {"-", false}, "Sir ගේ business එක": {"-", false},
	} {
		line, end, maybe := startsWithRecorded(text)
		rest := "-"
		if line != nil && line.text == dontKnowLine {
			rest = text[end:]
		}
		if rest != want.rest || maybe != want.maybe {
			t.Errorf("%q: rest %q, maybe %v", text, rest, maybe)
		}
	}
	if s := float64(len(dontKnowSound)) / ttsSampleRate; s < 6 || s > 8 {
		t.Errorf("the recording is %.1f s long", s)
	}
}

func dontKnowCall(t *testing.T, voice string, answer ...string) (*testCall, int) {
	t.Setenv("FILLER_PERCENT", "0")
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) {
		return "පාර්ක් කරන්න ඉඩ තියෙනවද?", false
	}
	f.brain = func(int, map[string]any) fakeAnswer { return fakeAnswer{words: answer} }
	c := newTestCall(t, f, func(o *CascadeOptions) { o.Config.VoiceID = voice })
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	return c, before
}

// lastLine waits until all of the answer was sent (long before it has been played) and returns her line and how many samples it had.
func (c *testCall) lastLine(before int) (string, int) {
	c.Helper()
	var l string
	eventually(c.T, "the whole line", func() bool {
		c.quiet(100)
		if n, _, _ := c.rec.get(); n == before {
			return false
		}
		c.a.mu.Lock()
		defer c.a.mu.Unlock()
		l = c.a.line.text
		return c.a.line.allMade
	})
	n, _, _ := c.rec.get()
	return strings.TrimSpace(l), n - before
}

func TestDontKnowPlaysTheRecording(t *testing.T) {
	c, before := dontKnowCall(t, fillerVoice, wordsOf(dontKnowLine)...)
	greeting := c.f.said()
	line, n := c.lastLine(before)
	if line != dontKnowLine || n != len(dontKnowSound) {
		t.Errorf("%q with %d samples, want %d", line, n, len(dontKnowSound))
	}
	if c.f.said() != greeting {
		t.Errorf("the voice was also asked to say %q", strings.TrimPrefix(c.f.said(), greeting))
	}
}

// The model sends pieces of words, as it does on a call.
func TestDontKnowInPieces(t *testing.T) {
	var pieces []string
	for rs := []rune(dontKnowLine + " Delivery තියෙනවා."); len(rs) > 0; rs = rs[min(3, len(rs)):] {
		pieces = append(pieces, string(rs[:min(3, len(rs))]))
	}
	c, before := dontKnowCall(t, fillerVoice, pieces...)
	greeting := c.f.said()
	line, n := c.lastLine(before)
	if line != dontKnowLine+" Delivery තියෙනවා." || n < len(dontKnowSound)+8000 {
		t.Errorf("%q with %d samples", line, n)
	}
	if rest := strings.TrimSpace(strings.TrimPrefix(c.f.said(), greeting)); rest != "Delivery තියෙනවා." {
		t.Errorf("the voice said %q", rest)
	}
}

func TestDontKnowThenTheRest(t *testing.T) {
	c, before := dontKnowCall(t, fillerVoice, append(wordsOf(dontKnowLine+" "), "Delivery ", "නම් ", "තියෙනවා.")...)
	greeting := c.f.said()
	line, n := c.lastLine(before)
	if line != dontKnowLine+" Delivery නම් තියෙනවා." || n < len(dontKnowSound)+8000 {
		t.Errorf("%q with %d samples", line, n)
	}
	if rest := strings.TrimSpace(strings.TrimPrefix(c.f.said(), greeting)); rest != "Delivery නම් තියෙනවා." {
		t.Errorf("the voice said %q", rest)
	}
}

// Another voice, or other words: everything is said as usual, nothing is lost or doubled.
func TestDontKnowNotTheRecording(t *testing.T) {
	for name, x := range map[string]struct{ voice, text string }{
		"another voice": {"hasini", dontKnowLine},
		"other words":   {fillerVoice, "Sir, මට ඒක මේ වෙලාවේ කියන්න බැහැ."},
		"cut short":     {fillerVoice, "Sir, මට ඒක"},
	} {
		t.Run(name, func(t *testing.T) {
			c, before := dontKnowCall(t, x.voice, wordsOf(x.text)...)
			line, _ := c.lastLine(before)
			if line != x.text || !strings.HasSuffix(strings.TrimSpace(c.f.said()), x.text) || strings.Count(c.f.said(), "මට ඒක") != 1 {
				t.Errorf("line %q, said %q", line, c.f.said())
			}
		})
	}
}

// The caller makes a sound during the recording: it stops, and goes on where it stopped when the sound was nothing.
func TestDontKnowInterruptedGoesOn(t *testing.T) {
	a := idle(t)
	a.closed.Store(false)
	r := a.newReply()
	r.rounds = []llmRound{{}}
	r.line = &spokenLine{}
	a.reply, a.line = r, r.line
	a.onWords(r, dontKnowLine+" ") // the answer is ready before it may be heard
	if len(r.recorded) != len(dontKnowSound) || r.line.fed != 0 || r.line.waiting != len(dontKnowSound) {
		t.Fatalf("waiting = %d, fed = %d", len(r.recorded), r.line.fed)
	}
	r.active, r.done = true, true
	a.release(r)
	if len(r.recorded) != 0 || r.line.fed != len(dontKnowSound) {
		t.Fatalf("fed = %d", r.line.fed)
	}
	time.Sleep(50 * time.Millisecond)
	a.interrupt()
	left := len(r.unplayed)
	if left < len(dontKnowSound)-4000 || left >= len(dontKnowSound) || !r.hold {
		t.Fatalf("still to play = %d", left)
	}
	if a.release(r); r.hold || len(r.unplayed) != 0 || r.line.fed != len(dontKnowSound) {
		t.Fatalf("fed = %d of %d", r.line.fed, len(dontKnowSound))
	}
}

func TestStartsWithDetails(t *testing.T) {
	for text, want := range map[string]struct{ found, maybe bool }{
		detailsLine: {true, false},
		"අපේ ඒඅයි calling agent එක ගැන විස්තර දැනගන්නද සර් call කලේ?": {true, false}, "අපේ AI calling agent එක ගැන විස්තර දැනගන්නද Sir call කළේ? ": {true, false},
		"අපේ ": {false, true}, "අපේ AI calling agent එක ගැන විස්තර දැනගන්නද Sir call ": {false, true},
		"අපේ packages තුනක් තියෙනවා.": {}, "අපේ AI agent එක": {},
		"අපේ AI calling agent එක ගැන විස්තර දැනගන්නද Ma'am call කරේ?": {}, // the recording says Sir
	} {
		line, end, maybe := startsWithRecorded(text)
		if found := line != nil && line.text == detailsLine && end == len(text); found != want.found || maybe != want.maybe {
			t.Errorf("%q: found %v, maybe %v", text, found, maybe)
		}
	}
	if s := float64(len(detailsSound)) / ttsSampleRate; s < 4 || s > 5 {
		t.Errorf("the recording is %.1f s long", s)
	}
}

// After the greeting nobody says anything: her next line is the recording, and it goes on over a hello.
func TestDetailsAfterTheGreeting(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) { return "හෙලෝ", false }
	f.brain = func(int, map[string]any) fakeAnswer { return fakeAnswer{words: wordsOf(detailsLine)} }
	c := newTestCall(t, f, func(o *CascadeOptions) {
		o.Greeting, o.Config.NaturalOpening, o.Config.VoiceID = openingLine, true, fillerVoice
	})
	c.answer()
	before, _, _ := c.rec.get()
	greeting := f.said()
	line, n := c.lastLine(before)
	if line != detailsLine || n != len(detailsSound) || f.said() != greeting {
		t.Fatalf("%q with %d samples, want %d; said %q", line, n, len(detailsSound), f.said())
	}
	c.quiet(1000)
	c.talk(400)
	c.quiet(900)
	if st := c.a.VoiceStats(); st["listening"] != 1 || st["interrupted"] != 0 || !c.a.IsModelSpeaking() {
		t.Errorf("a hello stopped it: %v", st)
	}
}

// A playbook that still has the older, longer sentence: the recording plays and the normal voice says the rest.
func TestDetailsThenTheOldQuestion(t *testing.T) {
	c, before := dontKnowCall(t, fillerVoice, wordsOf("අපේ AI calling agent එක ගැන විස්තර දැනගන්නද Sir call කළේ? විනාඩි දෙකක් කතා කරන්න පුළුවන්ද?")...)
	greeting := c.f.said()
	line, _ := c.lastLine(before)
	if line != detailsLine+" විනාඩි දෙකක් කතා කරන්න පුළුවන්ද?" {
		t.Errorf("%q", line)
	}
	eventually(t, "the recording and the rest", func() bool { n, _, _ := c.rec.get(); return n-before >= len(detailsSound)+8000 })
	if rest := strings.TrimSpace(strings.TrimPrefix(c.f.said(), greeting)); rest != "විනාඩි දෙකක් කතා කරන්න පුළුවන්ද?" {
		t.Errorf("the voice said %q", rest)
	}
}

func TestGreetingRecording(t *testing.T) {
	if s := float64(len(greetingSound)) / ttsSampleRate; s < 5 || s > 6 {
		t.Errorf("the recording is %.1f s long", s)
	}
	for name, x := range map[string]struct {
		voice, text string
		recorded    bool
	}{
		"the greeting":  {fillerVoice, greetingLine + "\n", true},
		"another voice": {"hasini", greetingLine, false},
		"a new text":    {fillerVoice, strings.Replace(greetingLine, "දැන් ", "", 1), false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeChain(t)
			c := newTestCall(t, f, func(o *CascadeOptions) {
				o.Greeting, o.Config.VoiceID, o.Config.Speed, o.DeferStart = x.text, x.voice, 1.1, true
			})
			c.a.TriggerGreeting()
			line, n := c.lastLine(0)
			if line != strings.TrimSpace(x.text) {
				t.Errorf("the call log says %q", line)
			}
			if (n == len(greetingSound)) != x.recorded || (x.recorded && strings.Contains(f.said(), "Buildstart")) {
				t.Errorf("%d samples, the voice was asked for %q", n, f.said())
			}
		})
	}
}

// The caller speaks over the recorded greeting: it stops, and only what they heard is in the call log.
func TestGreetingRecordingInterrupted(t *testing.T) {
	c := newTestCall(t, newFakeChain(t), func(o *CascadeOptions) { o.Greeting, o.Config.VoiceID = greetingLine, fillerVoice })
	c.a.TriggerGreeting()
	eventually(t, "the greeting", func() bool { n, _, _ := c.rec.get(); return n > 0 })
	c.voice(700)
	if _, i, _ := c.rec.get(); i != 1 {
		t.Fatal("the greeting can be interrupted")
	}
	c.a.Close()
	if got := c.lines(); len(got) == 0 || strings.Contains(got[0], "call back") {
		t.Fatalf("call log = %v", got)
	}
}
