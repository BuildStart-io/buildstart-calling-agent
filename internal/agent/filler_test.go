package agent

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestFillersFor(t *testing.T) {
	for text, want := range map[string][]string{
		"මේකෙ ගාන කීයද?": fillersThinking, "ඔව්, ඒක කරන්නේ කොහොමද": fillersThinking, "ඩිලිවරි තියෙනවද": fillersThinking,
		"தமிழ்ல பேச முடியுமா?": fillersThinking, "How much is it": fillersThinking, "ස්තූතියි, තව එකක් අහන්නද?": fillersThinking,
		"මම කොළඹ සැලෝන් එකක් කරනවා": fillersListening, "මගේ නම අනුහස්": fillersListening, "I have a small shop in Kandy": fillersListening,
		"ඔව් කියන්න": fillersListening, "පුළුවන්": fillersListening, "මට ප්‍රයිසස් ටික ආපහු කියන්න": fillersListening,
		"මට ප්‍රශ්නයක් තියෙනවා": fillersTrouble, "ඇයි මේක කැඩිලා තියෙන්නේ?": fillersTrouble, "It is too expensive": fillersTrouble,
		"මට ඒක එපා": fillersPausing, "නෑ": fillersPausing, "හරි එතකොට": fillersPausing,
		"ඔව්": nil, "හරි හරි": nil, "ඔව් මිස්": nil, "හලෝ": nil, "Hello?": nil, "ok": nil, "හ්ම්": nil,
		"බොහොම ස්තූතියි": nil, "thank you, bye": nil, "": nil, "...": nil,
	} {
		if got := fillersFor(text); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

func TestFillerSounds(t *testing.T) {
	if len(fillerSounds) != 5 {
		t.Fatalf("%d sounds, want 5", len(fillerSounds))
	}
	for name, pcm := range fillerSounds {
		if ms := len(pcm) / 16; ms < 400 || ms > 1200 {
			t.Errorf("%s is %d ms long", name, ms)
		}
	}
	for _, kind := range [][]string{fillersThinking, fillersListening, fillersPausing, fillersTrouble} {
		if len(kind) <= fillerNotLast {
			t.Errorf("%v: too few to choose from", kind)
		}
	}
	for name := range fillerSounds {
		if strings.Contains(name, "aa") {
			t.Errorf("%s: no \"ආ\" sounds", name)
		}
	}
	t.Setenv("FILLER_PERCENT", "")
	if n := fillerChance(fillerVoice); n != fillerPercent {
		t.Errorf("chance = %d", n)
	}
	if n := fillerChance("another"); n != 0 {
		t.Errorf("another voice: chance = %d", n)
	}
	t.Setenv("FILLER_PERCENT", "0")
	if n := fillerChance(fillerVoice); n != 0 {
		t.Errorf("switched off: chance = %d", n)
	}
}

// idle is an agent whose loop has stopped, to call its parts directly.
func idle(t *testing.T) *CascadeAgent {
	a := NewCascadeAgent(CascadeOptions{Config: CascadeConfig{VoiceID: fillerVoice}, Greeting: "x"}, nil)
	a.Close()
	time.Sleep(20 * time.Millisecond)
	return a
}

func (a *CascadeAgent) waiting(text string, silent time.Duration) *cascadeReply {
	r := a.newReply()
	r.active, r.thinking, r.line, r.lastLoud, r.fillers = true, true, &spokenLine{}, time.Now().Add(-silent), fillersFor(text)
	a.reply, a.line, a.playUntil, a.fillerEnd = r, r.line, time.Time{}, time.Time{}
	return r
}

// Seven in ten turns get a sound, never one of the last two.
func TestFillerChoice(t *testing.T) {
	a := idle(t)
	texts := []string{"කීයද?", "මම කොළඹ සැලෝන් එකක් කරනවා", "මට ඒක එපා"}
	const turns = 6000
	for i := range turns {
		last, n := slices.Clone(a.fillersUsed), a.stats.fillers
		a.waiting(texts[i/7%3], fillerAfter)
		a.fillSilence(time.Now())
		if a.stats.fillers > n && slices.Contains(last, a.fillersUsed[len(a.fillersUsed)-1]) {
			t.Fatalf("%v again after %v", a.fillersUsed, last)
		}
	}
	if share := 100 * a.stats.fillers / turns; share < fillerPercent-3 || share > fillerPercent+3 {
		t.Errorf("a sound in %d%% of the turns", share)
	}
}

func TestFillerOnlyIntoSilence(t *testing.T) {
	a := idle(t)
	a.fillerChance = 100
	for name, c := range map[string]struct {
		silent time.Duration
		change func(r *cascadeReply)
		plays  bool
	}{
		"in time":          {fillerAfter, nil, true},
		"too early":        {fillerAfter - 100*time.Millisecond, nil, false},
		"too late":         {fillerLatest + 100*time.Millisecond, nil, false},
		"words are there":  {fillerAfter, func(r *cascadeReply) { r.firstWord = time.Now() }, false},
		"fixed line":       {fillerAfter, func(r *cascadeReply) { r.text = "x" }, false},
		"caller is back":   {fillerAfter, func(r *cascadeReply) { r.hold = true }, false},
		"not finished yet": {fillerAfter, func(r *cascadeReply) { r.active = false }, false},
		"still playing":    {fillerAfter, func(*cascadeReply) { a.playUntil = time.Now().Add(time.Second) }, false},
	} {
		before := a.stats.fillers
		r := a.waiting("කීයද?", c.silent)
		if c.change != nil {
			c.change(r)
		}
		a.fillSilence(time.Now())
		a.fillSilence(time.Now())
		if got := a.stats.fillers - before; got > 1 || (got == 1) != c.plays {
			t.Errorf("%s: %d sounds, want one: %v", name, got, c.plays)
		}
	}
}

// The answer is already waiting behind the sound when the caller speaks again: all of the answer is kept, none of the sound.
func TestFillerInterruptedKeepsTheWholeAnswer(t *testing.T) {
	a := idle(t)
	a.closed.Store(false)
	a.fillerChance = 100
	a.tail = make([]float32, 3*ttsSampleRate) // the line before
	r := a.waiting("කීයද?", fillerAfter)
	a.fillSilence(time.Now())
	r.text = "x"
	a.feed(r, make([]float32, 8000))
	if n, _ := r.line.heard(1, 8000+len(fillerSounds["12-mm-calm"])); n != 0 {
		t.Errorf("%d characters count as heard during the sound", n)
	}
	if !a.stopFiller(time.Now()) || len(r.unplayed) != 8000 || r.line.fed != 0 || len(r.again) != 0 || !r.hold || a.playing() {
		t.Fatalf("unplayed = %d, fed = %d, again = %d, hold = %v", len(r.unplayed), r.line.fed, len(r.again), r.hold)
	}
	if a.release(r); r.line.fed != 8000 || r.hold {
		t.Fatalf("went on with %d samples", r.line.fed)
	}
	if a.stopFiller(time.Now()) {
		t.Fatal("the sound is over")
	}
}

// slowThought is long enough for a sound, and just too short for the model to be asked a second time.
const slowThought = llmAskAgainAfter - 50*time.Millisecond

// fillerCall is a call in which she has already said something after the greeting.
func fillerCall(t *testing.T, think time.Duration) *testCall {
	c := newFillerCall(t, think)
	c.a.post(func() { c.a.history.addReply(&cascadeReply{text: "x"}) })
	return c
}

func newFillerCall(t *testing.T, think time.Duration) *testCall {
	t.Setenv("FILLER_PERCENT", "100")
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) { return "මේකෙ ගාන කීයද?", false }
	f.brain = func(int, map[string]any) fakeAnswer {
		return fakeAnswer{words: []string{"හරි ", "සර්, ", "මම ", "කියන්නම්."}, delay: think}
	}
	c := newTestCall(t, f, func(o *CascadeOptions) { o.Config.VoiceID = fillerVoice })
	c.answer()
	return c
}

func fillers(c *testCall) int { return c.a.VoiceStats()["fillers"].(int) }

func TestCascadeFiller(t *testing.T) {
	c := fillerCall(t, slowThought)
	before, _, _ := c.rec.get()
	c.talk(400)
	stopped := time.Now()
	c.quiet(800)
	if n, _, _ := c.rec.get(); n != before {
		t.Fatal("a sound before 0.9 s")
	}
	eventually(t, "sound", func() bool { c.quiet(20); n, _, _ := c.rec.get(); return n > before })
	if at := time.Since(stopped); at > fillerAfter+150*time.Millisecond {
		t.Errorf("the sound came after %v", at)
	}
	n, _, _ := c.rec.get()
	if !slices.ContainsFunc(fillersThinking, func(s string) bool { return len(fillerSounds[s]) == n-before }) {
		t.Errorf("%d samples are no thinking sound", n-before)
	}
	eventually(t, "answer", func() bool {
		c.quiet(100)
		return strings.Contains(strings.Join(c.lines(), "|"), "කියන්නම්.")
	})
	c.quiet(300)
	_, interrupts, lines := c.rec.get()
	if fillers(c) != 1 || interrupts != 0 {
		t.Errorf("%d sounds, %d interruptions", fillers(c), interrupts)
	}
	if last := lines[len(lines)-1]; last.Role != "assistant" || strings.TrimSpace(last.Text) != "හරි සර්, මම කියන්නම්." {
		t.Errorf("transcript: %+v", lines)
	}
	if ms := c.a.VoiceStats()["reply_ms_p50"].(int); ms < 1500 { // the reply time stays the time to the real answer
		t.Errorf("reply time = %d ms", ms)
	}
}

// The first answer after the greeting comes without a sound, the next one with it.
func TestCascadeNoFillerRightAfterTheGreeting(t *testing.T) {
	c := newFillerCall(t, slowThought)
	c.talk(400)
	eventually(t, "first answer", func() bool {
		c.quiet(100)
		return strings.Contains(strings.Join(c.lines(), "|"), "කියන්නම්.")
	})
	if n := fillers(c); n != 0 {
		t.Fatalf("%d sounds before the first answer", n)
	}
	c.quiet(300)
	c.talk(400)
	eventually(t, "sound before the second answer", func() bool { c.quiet(20); return fillers(c) == 1 })
}

func TestPastGreeting(t *testing.T) {
	h := &callHistory{}
	step := func(what string, want bool) {
		t.Helper()
		if got := h.pastGreeting(); got != want {
			t.Errorf("%s: %v, want %v", what, got, want)
		}
	}
	h.add("system", "x")
	step("start", false)
	h.addReply(&cascadeReply{text: "greeting"})
	h.add("user", "x")
	step("greeting", false)
	h.addReply(&cascadeReply{text: "x", cut: true})
	step("the caller went on before the answer was heard", false)
	h.addReply(&cascadeReply{})
	step("nothing to say", false)
	h.addReply(&cascadeReply{text: "x", cut: true, heardRunes: 1})
	step("answer, interrupted", true)
}

func TestCascadeFillerNotBeforeAFastAnswer(t *testing.T) {
	c := fillerCall(t, 0)
	c.talk(400)
	c.quiet(1500)
	if fillers(c) != 0 {
		t.Error("a sound although the answer was there")
	}
}

// The caller goes on during the sound: it stops, and they are not treated as talking over her.
func TestCascadeCallerGoesOnDuringFiller(t *testing.T) {
	c := fillerCall(t, slowThought)
	c.talk(400)
	eventually(t, "sound", func() bool { c.quiet(20); return fillers(c) == 1 })
	c.talk(400)
	if _, i, _ := c.rec.get(); i != 1 || c.a.playing() {
		t.Fatalf("interruptions = %d, playing = %v", i, c.a.playing())
	}
	c.quiet(700)
	eventually(t, "second question", func() bool { c.quiet(20); r, _, _ := c.f.count(); return r == 2 })
	msgs := c.f.request(1)
	if s := msgs[len(msgs)-1]; s["role"] != "user" || msgs[len(msgs)-2]["role"] != "user" {
		t.Errorf("the model sees %v", msgs[len(msgs)-2:])
	}
	eventually(t, "answer", func() bool {
		c.quiet(100)
		return strings.Contains(strings.Join(c.lines(), "|"), "කියන්නම්.")
	})
	c.quiet(500)
	if got := strings.Count(strings.Join(c.lines(), "|"), "කියන්නම්."); got != 1 {
		t.Errorf("answered %d times: %v", got, c.lines())
	}
}

// A cough during the sound changes nothing about the answer.
func TestCascadeNoiseDuringFiller(t *testing.T) {
	c := fillerCall(t, slowThought)
	c.talk(400)
	eventually(t, "sound", func() bool { c.quiet(20); return fillers(c) == 1 })
	c.f.mu.Lock()
	c.f.live = func(int, int) (string, bool) { return "", false }
	c.f.mu.Unlock()
	c.talk(400)
	eventually(t, "answer", func() bool {
		c.quiet(100)
		_, _, l := c.rec.get()
		return l[len(l)-1].Role == "assistant" && len(l) >= 3
	})
	r, _, _ := c.f.count()
	_, _, l := c.rec.get()
	if r != 1 || strings.TrimSpace(l[len(l)-1].Text) != "හරි සර්, මම කියන්නම්." {
		t.Errorf("requests = %d, transcript = %+v", r, l)
	}
}
