package agent

import (
	"math"
	"testing"
	"time"
)

func sine(n int, hz float64) []float32 {
	out := make([]float32, n)
	for i := range out {
		out[i] = float32(0.5 * math.Sin(2*math.Pi*hz*float64(i)/16000))
	}
	return out
}

func stretchAll(s *timeStretcher, in []float32, chunk int) []float32 {
	var out []float32
	for i := 0; i < len(in); i += chunk {
		out = append(out, s.Process(in[i:min(i+chunk, len(in))])...)
	}
	return append(out, s.Flush()...)
}

func TestTimeStretchIsShorterWithSamePitchAndNoClicks(t *testing.T) {
	in := sine(16000*4, 110)
	for _, speed := range []float64{1.1, 1.25, 1.5} {
		for _, chunk := range []int{100, 1600, 20000} {
			out := stretchAll(newTimeStretcher(speed), in, chunk)
			if got := float64(len(in)) / float64(len(out)); math.Abs(got-speed) > 0.04*speed {
				t.Errorf("speed %.2f chunk %d: real speed %.3f", speed, chunk, got)
			}
			crossings, maxStep := 0, 0.0
			for i := 1; i < len(out); i++ {
				if out[i-1] < 0 && out[i] >= 0 {
					crossings++
				}
				maxStep = math.Max(maxStep, math.Abs(float64(out[i]-out[i-1])))
			}
			if hz := float64(crossings) / (float64(len(out)) / 16000); math.Abs(hz-110) > 3 {
				t.Errorf("speed %.2f chunk %d: pitch %.1f Hz, want 110", speed, chunk, hz)
			}
			if maxStep > 0.05 { // the sine itself moves at most 0.022 per sample
				t.Errorf("speed %.2f chunk %d: click, step %.3f", speed, chunk, maxStep)
			}
		}
	}
}

func TestTimeStretchShortAndEmptyInput(t *testing.T) {
	s := newTimeStretcher(1.5)
	if n := len(s.Flush()); n != 0 {
		t.Fatalf("empty flush returned %d samples", n)
	}
	if n := len(stretchAll(s, sine(50, 200), 50)); n != 50 {
		t.Fatalf("short input: %d samples, want all 50", n)
	}
}

func TestElevenLabsVoiceSpeed(t *testing.T) {
	for in, want := range map[string]float64{
		"elevenlabs:a:Orus": 1, "elevenlabs:a:Orus:1.5": 1.5, "elevenlabs:a:Orus:1.25": 1.25, "elevenlabs:a:Orus:9": 1.5,
		"elevenlabs:a:Orus:0.7": 1, "elevenlabs:a:Orus:x": 1, "elevenlabs:a:Orus:NaN": 1, "Aoede": 1, "": 1,
	} {
		if got := ElevenLabsVoiceSpeed(in); got != want {
			t.Errorf("%q → %v, want %v", in, got, want)
		}
	}
}

// At 1.5x the greeting and replies are shorter, the held-back end is played too, and interrupted audio is dropped.
func TestElevenLabsAgentFasterPlayback(t *testing.T) {
	f := newFakeEL(t)
	rec := &recorder{}
	ea := NewElevenLabsAgent(ElevenLabsConfig{APIKey: "test-key", AgentID: "agent_x", BaseURL: f.srv.URL, Speed: 1.5,
		DynamicVariables: map[string]string{"first_message": "hi"}}, nil)
	ea.SetAudioCallbacks(rec.feed, rec.intr, rec.tr)
	if err := ea.Start(); err != nil {
		t.Fatal(err)
	}
	defer ea.Close()
	<-f.initVars
	c := <-f.conns
	near := func(n, want int) bool { return n > want*94/100 && n < want*106/100 }

	writeJSON(t, c, audioEvent(1, 24000))
	time.Sleep(250 * time.Millisecond)
	if n, _, _ := rec.get(); n != 0 {
		t.Fatalf("greeting played before answer: %d", n)
	}
	ea.TriggerGreeting()
	eventually(t, "greeting at 1.5x", func() bool { n, _, _ := rec.get(); return near(n, 16000) })

	before, _, _ := rec.get()
	writeJSON(t, c, audioEvent(2, 12000))
	writeJSON(t, c, audioEvent(2, 12000))
	eventually(t, "reply at 1.5x incl. its end", func() bool { n, _, _ := rec.get(); return near(n-before, 16000) })

	writeJSON(t, c, audioEvent(3, 4000))
	writeJSON(t, c, map[string]any{"type": "interruption", "interruption_event": map[string]any{"event_id": 3}})
	eventually(t, "interrupt", func() bool { _, i, _ := rec.get(); return i == 1 })
	before, _, _ = rec.get()
	time.Sleep(250 * time.Millisecond)
	if n, _, _ := rec.get(); n != before {
		t.Fatalf("%d samples of an interrupted reply played afterwards", n-before)
	}
}
