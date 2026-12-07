package audio

import (
	"math"
	"math/rand"
	"testing"
)

func sine(level, freq float64, n int) []int16 {
	f := make([]int16, 160)
	for i := range f {
		f[i] = int16(level * math.Sqrt2 * math.Sin(2*math.Pi*freq*float64(n*160+i)/8000))
	}
	return f
}

func TestNoiseGateFixedThreshold(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	hiss := func() []int16 {
		f := make([]int16, 160)
		for i := range f {
			f[i] = int16(rng.NormFloat64() * 100)
		}
		return f
	}
	var g NoiseGate
	for i := 0; i < 50; i++ {
		if FrameRMS(g.Process(hiss())) != 0 {
			t.Fatalf("hiss frame %d passed", i)
		}
	}
	// Long, loud-ish talking must never raise the threshold (the adaptive-floor bug).
	for i := 0; i < 500; i++ {
		g.Process(sine(3000, 300, i))
	}
	for i := 0; i < 20; i++ {
		g.Process(hiss())
	}
	if FrameRMS(g.Process(sine(500, 400, 0))) == 0 {
		t.Fatal("soft speech (-36 dBFS) gated after a long loud stretch")
	}
	passed := 0
	for i := 0; i < 30; i++ {
		if FrameRMS(g.Process(hiss())) > 0 {
			passed++
		}
	}
	if passed != gateHoldFrames {
		t.Fatalf("hold = %d, want %d", passed, gateHoldFrames)
	}
}

func TestEchoGuard(t *testing.T) {
	var e EchoGuard
	// Agent silent: everything passes, even quiet caller audio.
	if FrameRMS(e.Near(sine(300, 300, 0))) == 0 {
		t.Fatal("caller gated while agent silent")
	}
	// Agent speaking at -10 dBFS; echo comes back ~20 dB lower: must be removed.
	for i := 0; i < 10; i++ {
		e.Far(sine(10000, 500, i))
	}
	if FrameRMS(e.Near(sine(1000, 500, 0))) != 0 {
		t.Fatal("echo passed")
	}
	// Caller talking over the agent at a normal level: passes (real barge-in).
	if FrameRMS(e.Near(sine(4000, 300, 0))) == 0 {
		t.Fatal("real barge-in blocked")
	}
	// 800 ms after the agent stops, quiet caller audio passes again.
	for i := 0; i < echoWindowFrames; i++ {
		e.Far(make([]int16, 160))
	}
	if FrameRMS(e.Near(sine(300, 300, 0))) == 0 {
		t.Fatal("guard did not release after the agent stopped")
	}
}
