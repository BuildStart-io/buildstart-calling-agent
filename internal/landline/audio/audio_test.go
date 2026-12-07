package audio

import (
	"math"
	"testing"
)

func tone(freq, rate float64, n int) []float32 {
	out := make([]float32, n)
	for i := range out {
		out[i] = float32(0.5 * math.Sin(2*math.Pi*freq*float64(i)/rate))
	}
	return out
}

func rms(x []float32) float64 {
	var s float64
	for _, v := range x {
		s += float64(v) * float64(v)
	}
	return math.Sqrt(s / float64(len(x)))
}

func TestUpsamplerKeepsSpeechBand(t *testing.T) {
	var u Upsampler
	out := u.Process(nil, tone(1000, 8000, 8000))
	if len(out) != 16000 {
		t.Fatalf("len=%d", len(out))
	}
	got := rms(out[1000:])
	if math.Abs(got-0.3536) > 0.03 {
		t.Fatalf("1 kHz rms after upsampling = %.4f, want ~0.354", got)
	}
}

func TestDownsamplerRejectsAliases(t *testing.T) {
	var d Downsampler
	pass := d.Process(nil, tone(1000, 16000, 16000))
	if len(pass) != 8000 || math.Abs(rms(pass[500:])-0.3536) > 0.03 {
		t.Fatalf("1 kHz passband rms=%.4f len=%d", rms(pass[500:]), len(pass))
	}
	var d2 Downsampler
	stop := d2.Process(nil, tone(6000, 16000, 16000))
	if r := rms(stop[500:]); r > 0.02 {
		t.Fatalf("6 kHz should be filtered before decimation, rms=%.4f", r)
	}
}

func TestPlayout(t *testing.T) {
	p := NewPlayout(1)
	p.Push(make([]float32, 100))
	if f := p.Frame(160); len(f) != 160 || p.Len() != 0 {
		t.Fatalf("frame len %d, left %d", len(f), p.Len())
	}
	p.Push(make([]float32, 9000))
	if p.Len() != 8000 {
		t.Fatalf("cap not enforced: %d", p.Len())
	}
	p.Flush()
	if p.Len() != 0 {
		t.Fatal("flush")
	}
}

func TestFloatInt16(t *testing.T) {
	f := Int16ToFloat(nil, []int16{0, 16384, -32768})
	i := FloatToInt16(nil, append(f, 2, float32(math.NaN())))
	want := []int16{0, 16383, -32767 - 1, 32767, 0}
	for k := range want {
		if d := int(i[k]) - int(want[k]); d < -1 || d > 1 {
			t.Fatalf("%d: got %d want %d", k, i[k], want[k])
		}
	}
}
