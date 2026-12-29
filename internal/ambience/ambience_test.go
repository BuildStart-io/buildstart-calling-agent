package ambience

import (
	"math"
	"testing"
)

func db(x []float32) float64 {
	s := 0.0
	for _, v := range x {
		s += float64(v) * float64(v)
	}
	return 20 * math.Log10(math.Sqrt(s/float64(len(x)))+1e-9)
}

// The sound is there for as long as the call lasts, also after the recording starts again, at an even and low level.
func TestThroughoutTheCall(t *testing.T) {
	for _, n := range names {
		for _, step := range []int{1, 2} {
			b := &Bed{pcm: sounds[n], step: step, gain: level}
			frame := 960 / step // 60 ms
			loop := b.len() / step / frame
			var second []float32
			last := float32(0)
			for i := 0; i < 2*loop+50; i++ {
				f := make([]float32, frame)
				b.Mix(f)
				if d := math.Abs(float64(f[0] - last)); i > 0 && d > 0.05 {
					t.Fatalf("%s: a click of %.3f at frame %d", n, d, i)
				}
				last = f[frame-1]
				if second = append(second, f...); len(second) >= rate/step {
					if l := db(second); l < -50 || l > -35 {
						t.Fatalf("%s: %.1f dB at %d s", n, l, i*60/1000)
					}
					second = second[:0]
				}
			}
		}
	}
}

func TestMixKeepsTheVoice(t *testing.T) {
	b := New(16000)
	f, loud := make([]float32, 16000), make([]float32, 16000)
	for i := range f {
		f[i] = 0.2 * float32(math.Sin(float64(i)/10))
		loud[i] = 1
	}
	before := append([]float32(nil), f...)
	if b.Mix(f); math.Abs(db(f)-db(before)) > 0.3 {
		t.Fatalf("her voice changed from %.1f to %.1f dB", db(before), db(f))
	}
	b.Mix(loud)
	for _, v := range loud {
		if v > 1 {
			t.Fatal("clipped")
		}
	}
	(*Bed)(nil).Mix(before) // no sound: nothing happens
}

func TestBothSoundsAndNewPlaces(t *testing.T) {
	seen, places := map[string]int{}, map[int]bool{}
	for range 200 {
		b := New(8000)
		seen[b.Name]++
		places[b.pos] = true
	}
	if len(seen) != 2 || seen["open-office"] < 60 || seen["waiting-room"] < 60 || len(places) < 150 {
		t.Fatalf("not by chance: %v, %d places", seen, len(places))
	}
}
