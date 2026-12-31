package agent

import (
	"fmt"
	"strings"
	"testing"
)

const (
	openingLine  = "හෙලෝ Sir, මම Hasini. Call එකට ආපහු කතා කරන්නේ" // 3.4 seconds here
	openingAsks  = "හෙලෝ Sir, මම Hasini. මම කොහොමද උදව් කරන්න ඕනේ?"
	openingAfter = "අපේ agent එක ගැන විස්තර දැනගන්නද call කළේ? විනාඩි දෙකක් කතා කරන්න පුළුවන්ද?"
)

// openingCall is a call that has just been answered; heard is what the caller says, turn by turn.
func openingCall(t *testing.T, on bool, greeting string, heard ...string) *testCall {
	f := newFakeChain(t)
	f.live = func(turn, _ int) (string, bool) { return heard[min(turn, len(heard)-1)], false }
	f.brain = func(int, map[string]any) fakeAnswer { return fakeAnswer{words: wordsOf(openingAfter)} }
	n := greetingNo.Add(1) // never cached
	c := newTestCall(t, f, func(o *CascadeOptions) {
		o.Greeting = strings.Replace(greeting, "Hasini", fmt.Sprintf("Hasini %d", n), 1)
		o.Config.NaturalOpening, o.Config.TurnTimeoutS = on, 7
	})
	if err := c.a.Start(); err != nil {
		t.Fatal(err)
	}
	c.a.TriggerGreeting()
	eventually(t, "greeting", func() bool { n, _, _ := c.rec.get(); return n > 0 })
	return c
}

func requests(c *testCall) int { n, _, _ := c.f.count(); return n }

func lastCue(c *testCall, n int) string {
	ms := c.f.request(n)
	return fmt.Sprint(ms[len(ms)-1]["content"])
}

// A hello during the greeting doesn't stop it, however long, and she goes straight on after it.
func TestOpeningHelloDuringTheGreeting(t *testing.T) {
	for name, say := range map[string]func(c *testCall){
		"short":           func(c *testCall) { c.quiet(1000); c.talk(400) },
		"clear and long":  func(c *testCall) { c.quiet(1000); c.voice(900) },
		"at the very end": func(c *testCall) { c.quiet(2500); c.talk(400) },
	} {
		for _, words := range []string{"හෙලෝ.", "ඔව් කියන්න."} {
			t.Run(name+" "+words, func(t *testing.T) {
				t.Parallel()
				c := openingCall(t, true, openingLine, words)
				say(c)
				// (Her answer is thought up while it isn't clear yet that it was only a hello; that one is thrown away.)
				eventually(t, "her next line", func() bool { c.quiet(20); n := requests(c); return n > 0 && lastCue(c, n-1) == openingCue })
				if got := c.lines(); len(got) != 1 || !strings.HasSuffix(got[0], "ආපහු කතා කරන්නේ") {
					t.Errorf("the greeting was cut or answered: %v", got)
				}
				if c.a.VoiceStats()["listening"] != 1 {
					t.Errorf("stats = %v", c.a.VoiceStats())
				}
			})
		}
	}
}

// Nobody says anything: she goes on after a moment, once.
func TestOpeningSilence(t *testing.T) {
	c := openingCall(t, true, openingLine, "")
	eventually(t, "end of the greeting", func() bool { c.quiet(20); return !c.a.IsModelSpeaking() })
	c.quiet(700)
	if requests(c) != 0 {
		t.Fatal("no moment for the caller to answer")
	}
	c.quiet(600)
	if requests(c) != 1 || lastCue(c, 0) != openingCue {
		t.Fatalf("%d requests", requests(c))
	}
	c.quiet(3000) // her line takes more than five seconds
	eventually(t, "her next line", func() bool {
		c.quiet(100)
		return strings.Contains(c.f.said(), "පුළුවන්ද?") && !c.a.IsModelSpeaking()
	})
	c.quiet(2500)
	if requests(c) != 1 {
		t.Fatal("after her question the caller has the usual time")
	}
	if fillers(c) != 0 {
		t.Fatal("no sound before her first words")
	}
}

// A real question, or words after the greeting, are answered as always.
func TestOpeningRealWords(t *testing.T) {
	t.Run("question over the greeting", func(t *testing.T) {
		t.Parallel()
		c := openingCall(t, true, openingLine, "කවුද කතා කරන්නේ?")
		c.quiet(1000)
		c.voice(700)
		c.quiet(900)
		eventually(t, "answer", func() bool { return requests(c) == 1 })
		if ms := fmt.Sprint(c.f.request(0)); !strings.Contains(ms, "කවුද කතා කරන්නේ?") || strings.Contains(ms, openingCue) {
			t.Errorf("the model was asked %q", ms)
		}
		if got := c.lines(); !strings.HasSuffix(got[0], "…") {
			t.Errorf("call log = %v", got)
		}
	})
	t.Run("hello after the greeting", func(t *testing.T) {
		t.Parallel()
		c := openingCall(t, true, openingLine, "හෙලෝ")
		eventually(t, "end of the greeting", func() bool { c.quiet(20); return !c.a.IsModelSpeaking() })
		c.quiet(300)
		c.talk(400)
		c.quiet(900)
		if requests(c) != 1 || lastCue(c, 0) != "හෙලෝ" {
			t.Errorf("%d requests, %q", requests(c), lastCue(c, 0))
		}
	})
}

// A greeting that asks something waits for the answer, and without the switch nothing is different.
func TestOpeningOnlyWhereItBelongs(t *testing.T) {
	for name, c := range map[string]struct {
		on       bool
		greeting string
	}{"question": {true, openingAsks}, "off": {false, openingLine}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			call := openingCall(t, c.on, c.greeting, "හෙලෝ")
			eventually(t, "end of the greeting", func() bool { call.quiet(20); return !call.a.IsModelSpeaking() })
			call.quiet(3000)
			if requests(call) != 0 {
				t.Error("she didn't wait")
			}
		})
	}
	t.Run("off: hello stops the greeting as before", func(t *testing.T) {
		t.Parallel()
		c := openingCall(t, false, openingLine, "හෙලෝ")
		c.quiet(1000)
		c.talk(400)
		c.quiet(900)
		if ms := fmt.Sprint(c.f.request(0)); requests(c) != 1 || !strings.Contains(ms, "content:හෙලෝ role:user") {
			t.Errorf("%d requests, %s", requests(c), ms)
		}
	})
}

func TestHelloOnly(t *testing.T) {
	a := idle(t)
	greeting := &cascadeReply{greeting: true, intro: true, text: openingLine}
	next := &cascadeReply{intro: true, text: openingAfter}
	later := &cascadeReply{text: openingAfter}
	a.cfg.NaturalOpening = true
	for text, want := range map[string][3]bool{
		"හෙලෝ": {true, true, false}, "හලෝ සර්.": {true, true, false}, "ඔව්, හෙලෝ": {true, false, false},
		"ඔව් කියන්න": {true, false, false}, "கேளுங்க": {}, "சொல்லுங்க": {true, false, false},
		"හෙලෝ කවුද?": {}, "මේ කවුද": {}, "එපා": {}, "": {},
	} {
		if got := [3]bool{a.helloOnly(greeting, text), a.helloOnly(next, text), a.helloOnly(later, text)}; got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
	a.cfg.NaturalOpening = false
	if a.helloOnly(greeting, "හෙලෝ") || a.goesOnByItself(greeting) {
		t.Error("switched off")
	}
	if c, _ := ParseCascadeVoiceModel(`eltts:{"voice_id":"x"}`); c.NaturalOpening {
		t.Error("off unless it is sent")
	}
	if c, _ := ParseCascadeVoiceModel(`eltts:{"voice_id":"x","natural_opening":true}`); !c.NaturalOpening {
		t.Error("not read")
	}
}
