package call

import "testing"

func TestDuck(t *testing.T) {
	ones := func() []float32 {
		f := make([]float32, 960)
		for i := range f {
			f[i] = 1
		}
		return f
	}
	m := &CallManager{}
	same := func(when string) {
		t.Helper()
		f := ones()
		m.duckLocked(f)
		for _, v := range f {
			if v != 1 {
				t.Fatalf("%s: the audio was changed (%v)", when, v)
			}
		}
	}
	same("never used")
	m.Duck(0.5)
	f := ones()
	m.duckLocked(f)
	if f[0] < 0.99 || f[959] > 0.501 {
		t.Fatalf("going down: %v … %v", f[0], f[959])
	}
	for i := 1; i < len(f); i++ {
		if f[i] > f[i-1] {
			t.Fatal("the level must change evenly")
		}
	}
	f = ones()
	if m.duckLocked(f); f[0] != 0.5 || f[959] != 0.5 {
		t.Fatalf("softer: %v … %v", f[0], f[959])
	}
	m.Duck(1)
	m.duckLocked(ones())
	same("loud again")
}
