package agent

import (
	"math"
	"math/rand"
	"testing"
)

func TestVoicedMeter(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	tone := func(hz float64) func(int) float64 {
		return func(i int) float64 {
			x := 2 * math.Pi * hz * float64(i) / 16000
			return .2*math.Sin(x) + .1*math.Sin(3*x)
		}
	}
	for name, c := range map[string]struct {
		at        func(i int) float64
		low, high int // voiced frames of 50
	}{
		"low voice":  {tone(110), 47, 50},
		"high voice": {tone(240), 47, 50},
		"hiss":       {func(int) float64 { return .2 * rng.NormFloat64() }, 0, 2},
		"silence":    {func(int) float64 { return 0 }, 0, 0},
	} {
		var m voicedMeter
		for k := 0; k < 50; k++ {
			f := make([]float32, frameSamples)
			for i := range f {
				f[i] = float32(c.at(k*frameSamples + i))
			}
			m.add(f, true)
		}
		if m.voiced < c.low || m.voiced > c.high || m.loud != 50 {
			t.Errorf("%s: %d voiced, %d loud", name, m.voiced, m.loud)
		}
	}
	var m voicedMeter
	m.add(make([]float32, frameSamples), false)
	if m.loud != 0 || m.voiced != 0 {
		t.Error("a quiet frame counted")
	}
}
