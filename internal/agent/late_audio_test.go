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
	if n := silent(quietAgent(), 100); n != 0 {
		t.Fatalf("good line, 100 ms: %d frames of silence", n)
	}
	if n := silent(quietAgent(), 600); n != 30 {
		t.Fatalf("good line, 600 ms: %d frames of silence, want 30", n)
	}
	a := quietAgent()
	a.CallerAudioLate(700 * time.Millisecond)
	if n := silent(a, 600); n != 0 {
		t.Fatalf("while a piece is missing: %d frames of silence", n)
	}
	a = quietAgent()
	a.CallerAudioLate(0)
	if n := silent(a, 200); n != 0 {
		t.Fatalf("bad line, 200 ms: %d frames of silence", n)
	}
	if n := silent(a, 600); n != 30 {
		t.Fatalf("bad line, 600 ms: %d frames of silence, want 30: the turn must end as fast as before", n)
	}
}

func TestLateAudioReachesTheFallbackAgent(t *testing.T) {
	fb := &GeminiLiveAgent{}
	a := &CascadeAgent{}
	a.fallback = fb
	a.CallerAudioLate(time.Second)
	if !fb.lateAudio.waiting(time.Now()) || a.lateAudio.badLine() {
		t.Fatal("the agent that has the call must be told")
	}
}
