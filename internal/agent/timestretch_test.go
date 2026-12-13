package agent

import (
	"math"
	"testing"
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
