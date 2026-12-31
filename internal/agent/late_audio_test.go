package agent

import (
	"testing"
	"time"
)

// quietAgent is a call where the caller has just started to talk.
func quietAgent() *CascadeAgent {
	a := &CascadeAgent{det: newTurnDetector(CascadeConfig{MinSpeechMs: 100, BargeInMs: 300, SpeculativeMs: 300, EndSilenceMs: 600})}
	a.det.in = true
	return a
}

func TestMissingAudioIsNotSilence(t *testing.T) {
	t0 := time.Now()
	silent := func(a *CascadeAgent, ms int) int {
		a.lastAudio, a.frameAt = t0, t0
		for at := 20; at <= ms; at += 20 {
			a.lineQuiet(t0.Add(time.Duration(at)*time.Millisecond), func(time.Time) { a.det.sil++ })
		}
		return a.det.sil
	}
	for ms, want := range map[int]int{100: 0, 260: 0, 280: 14, 300: 15, 600: 30} { // the silence is counted from its beginning
		if n := silent(quietAgent(), ms); n != want {
			t.Errorf("nothing for %d ms: %d frames of silence, want %d", ms, n, want)
		}
	}
	a := quietAgent()
	a.CallerAudioLate(700 * time.Millisecond)
	if n := silent(a, 600); n != 0 {
		t.Errorf("while a piece is missing: %d frames of silence", n)
	}
	a = quietAgent()
	a.CallerAudioLate(0)
	if n := silent(a, 600); n != 30 {
		t.Errorf("after a missing piece: %d frames of silence, want 30", n)
	}
	a = quietAgent()
	a.det.early = 2
	if n := silent(a, 100); n != 0 {
		t.Errorf("a short early pause: %d frames of silence after 100 ms", n)
	}
}

// The first short pause is found as early as before: waiting for uneven audio must not make the answers slower.
func TestQuietLineIsNotSlower(t *testing.T) {
	a := quietAgent()
	t0 := time.Now()
	a.lastAudio, a.frameAt = t0, t0
	var early, end int
	for at := 20; at <= 800 && end == 0; at += 20 {
		a.lineQuiet(t0.Add(time.Duration(at)*time.Millisecond), func(time.Time) {
			switch a.det.push(0, 0, false) {
			case turnEarly:
				early = at
			case turnEnd:
				end = at
			}
		})
	}
	if early != 300 || end != 600 {
		t.Fatalf("first pause after %d ms, end after %d ms", early, end)
	}
}

func TestLateAudioReachesTheFallbackAgent(t *testing.T) {
	fb := &GeminiLiveAgent{}
	a := &CascadeAgent{}
	a.fallback = fb
	a.CallerAudioLate(time.Second)
	if !fb.lateAudio.waiting(time.Now()) || a.lateAudio.waiting(time.Now()) {
		t.Fatal("the agent that has the call must be told")
	}
}
