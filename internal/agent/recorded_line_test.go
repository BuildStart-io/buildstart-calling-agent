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
		end, maybe := startsWithDontKnow(text)
		rest := "-"
		if end > 0 {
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
