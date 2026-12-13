package agent

import "math"

// voicedMeter counts how long a sound has been a human voice. Vowels have a pitch; knocks, coughs, wind and paper don't.
// It decides whether a sound during the agent's speech is worth stopping for.
type voicedMeter struct {
	window []float32 // the last 40 ms, at 8 kHz
	voiced int       // frames with a voice in them
	loud   int       // frames with any sound
}

const (
	voicedRate   = ttsSampleRate / 2
	voicedWindow = voicedRate * 40 / 1000
	voicedMinLag = voicedRate / 400 // Hz
	voicedMaxLag = voicedRate / 75
	voicedScore  = 0.6
)

func (m *voicedMeter) add(frame []float32, loud bool) {
	for i := 0; i+1 < len(frame); i += 2 {
		m.window = append(m.window, (frame[i]+frame[i+1])/2)
	}
	if n := len(m.window) - voicedWindow; n > 0 {
		m.window = append(m.window[:0], m.window[n:]...)
	}
	if !loud {
		return
	}
	m.loud++
	if hasPitch(m.window) {
		m.voiced++
	}
}

// hasPitch: does x repeat itself at a distance that fits a human voice?
func hasPitch(x []float32) bool {
	if len(x) < voicedWindow {
		return false
	}
	var mean float32
	for _, v := range x {
		mean += v
	}
	mean /= float32(len(x))
	for lag := voicedMinLag; lag <= voicedMaxLag; lag++ {
		var dot, e1, e2 float64
		for i := lag; i < len(x); i++ {
			p, q := float64(x[i]-mean), float64(x[i-lag]-mean)
			dot += p * q
			e1 += p * p
			e2 += q * q
		}
		if e1 > 0 && e2 > 0 && dot/math.Sqrt(e1*e2) >= voicedScore {
			return true
		}
	}
	return false
}
