package agent

import "math"

// timeStretcher plays speech faster without changing its pitch (WSOLA: it drops short, similar-sounding stretches and
// cross-fades the joins). It works on a stream: Process returns what is ready, Flush returns the rest at a pause.
// ElevenLabs' own speed setting has no effect on the eleven_v4 voices, so the engine does it.
type timeStretcher struct {
	speed float64
	in    []float32
	tail  []float32 // end of the last output segment, still to be cross-faded with the next one
	frac  float64
}

const (
	stretchSegment = 640 // 40 ms at 16 kHz
	stretchOverlap = 128 // 8 ms
	stretchSeek    = 240 // 15 ms: covers a full pitch period of a low male voice
)

func newTimeStretcher(speed float64) *timeStretcher { return &timeStretcher{speed: speed} }

func (s *timeStretcher) Process(pcm []float32) []float32 {
	if s.speed <= 1 {
		return pcm
	}
	s.in = append(s.in, pcm...)
	const hop = stretchSegment - stretchOverlap
	need := stretchSeek + stretchSegment
	if n := int(s.speed*hop) + 1; n > need {
		need = n
	}
	out := make([]float32, 0, int(float64(len(pcm))/s.speed)+stretchSegment)
	pos := 0
	for len(s.in)-pos >= need {
		seg := s.in[pos:]
		off := 0
		if s.tail != nil {
			off = bestOffset(s.tail, seg, stretchSeek)
			out = crossFade(out, s.tail, seg[off:])
		} else {
			out = append(out, seg[:stretchOverlap]...)
		}
		out = append(out, seg[off+stretchOverlap:off+hop]...)
		s.tail = append(s.tail[:0], seg[off+hop:off+stretchSegment]...)
		step := s.speed*hop + s.frac
		s.frac = step - math.Floor(step)
		pos += int(step)
	}
	s.in = append(s.in[:0], s.in[pos:]...)
	return out
}

// Flush returns everything still buffered (a few tens of ms, at normal speed) and starts fresh. The output ends exactly
// where the input ended, so audio that follows continues without a click.
func (s *timeStretcher) Flush() []float32 {
	var out []float32
	switch {
	case s.tail == nil:
		out = append(out, s.in...)
	case len(s.in) < stretchOverlap:
		out = append(out, s.tail...)
	default:
		off := bestOffset(s.tail, s.in, min(stretchSeek, len(s.in)-stretchOverlap+1))
		out = crossFade(out, s.tail, s.in[off:])
		out = append(out, s.in[off+stretchOverlap:]...)
	}
	s.Reset()
	return out
}

func (s *timeStretcher) Reset() {
	s.in, s.tail, s.frac = s.in[:0], nil, 0
}

func crossFade(out, a, b []float32) []float32 {
	for i := 0; i < stretchOverlap; i++ {
		w := float32(i) / stretchOverlap
		out = append(out, a[i]*(1-w)+b[i]*w)
	}
	return out
}

// bestOffset finds where in x (first n positions) the waveform continues tail most smoothly.
func bestOffset(tail, x []float32, n int) int {
	best, bestScore := 0, math.Inf(-1)
	for off := 0; off < n; off++ {
		var dot, energy float64
		for i, t := range tail {
			v := float64(x[off+i])
			dot += float64(t) * v
			energy += v * v
		}
		if score := dot / math.Sqrt(energy+1e-9); score > bestScore {
			best, bestScore = off, score
		}
	}
	return best
}
