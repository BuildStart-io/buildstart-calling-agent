package agent

import (
	"math"
	"math/rand"
	"testing"
)

// voiceLike is loud "speech" at level v, or breath noise.
func voiceLike(ms int, v float64, rnd *rand.Rand) []float32 {
	out := make([]float32, ms*ttsSampleRate/1000)
	for i := range out {
		if v > 0.05 {
			out[i] = float32(v * math.Sqrt2 * math.Sin(2*math.Pi*220*float64(i)/ttsSampleRate))
		} else {
			out[i] = float32(v * rnd.NormFloat64())
		}
	}
	return out
}

func TestPauseTamer(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	say := func(ms int) []float32 { return voiceLike(ms, .2, rnd) }
	pause := func(ms int) (out []float32) { // silence, a breath of 300 ms, silence
		return append(append(voiceLike(ms-400, .0002, rnd), voiceLike(300, .005, rnd)...), voiceLike(100, .0002, rnd)...)
	}
	join := func(p ...[]float32) (out []float32) {
		for _, x := range p {
			out = append(out, x...)
		}
		return
	}
	run := func(p *pauseTamer, in []float32, chunk int) (out []float32) {
		for len(in) > 0 {
			n := min(chunk, len(in))
			out = append(out, p.Process(in[:n])...)
			in = in[n:]
		}
		return append(out, p.Flush()...)
	}
	ms := func(x []float32) int { return len(x) * 1000 / ttsSampleRate }

	for _, c := range []struct{ pause, want int }{{600, 390}, {450, 330}, {1500, 450}} {
		in := join(say(1000), pause(c.pause), say(500))
		whole := run(&pauseTamer{}, in, len(in))
		if got := ms(whole) - 1500; got < c.want-15 || got > c.want+15 {
			t.Errorf("a pause of %d ms became %d, want %d", c.pause, got, c.want)
		}
		for _, chunk := range []int{1, 77, 1600, 4001} { // the same whatever the pieces are
			got := run(&pauseTamer{}, in, chunk)
			if len(got) != len(whole) {
				t.Fatalf("pieces of %d: %d samples, want %d", chunk, len(got), len(whole))
			}
			for i := range got {
				if got[i] != whole[i] {
					t.Fatalf("pieces of %d: different at %d", chunk, i)
				}
			}
		}
		for i, v := range whole[:16000] { // words are untouched
			if v != in[i] {
				t.Fatal("speech was changed")
			}
		}
		end := whole[len(whole)-8000:]
		for i, v := range end {
			if v != in[len(in)-8000+i] {
				t.Fatal("speech after the pause was changed")
			}
		}
		if b := rms(whole[16000+2400 : len(whole)-8000-480]); b > .002 {
			t.Errorf("the breath is still there: %.4f", b)
		}
	}
	// Speech without long pauses goes through as it is, short breaks between words too.
	in := join(say(700), voiceLike(200, .001, rnd), say(300), voiceLike(90, 0, rnd), say(400))
	if out := run(&pauseTamer{}, in, 1600); len(out) != len(in) {
		t.Errorf("%d samples became %d", len(in), len(out))
	}
	// Nothing waits while she speaks; in a pause only the part after the first 100 ms does.
	p := &pauseTamer{}
	if out := p.Process(say(1000)); ms(out) != 1000 {
		t.Errorf("held back %d ms of speech", 1000-ms(out))
	}
	if out := p.Process(voiceLike(300, 0, rnd)); ms(out) != 100 {
		t.Errorf("%d ms of the pause sent", ms(out))
	}
	// The voice was late in the middle of a pause: what had waited is sent, and the next word comes whole.
	if out := p.Flush(); ms(out) < 100 || ms(out) > 200 {
		t.Errorf("flushed %d ms", ms(out))
	}
	if out := p.Process(join(voiceLike(100, 0, rnd), say(200))); ms(out) < 260 || ms(out) > 300 {
		t.Errorf("went on with %d ms", ms(out))
	}
	// A silent or empty stream is fine.
	if p := (&pauseTamer{}); len(p.Process(nil)) != 0 || len(p.Flush()) != 0 || ms(run(p, make([]float32, 16000), 500)) > 1000 {
		t.Error("silence")
	}
}

func BenchmarkPauseTamer(b *testing.B) {
	in := voiceLike(1000, .2, rand.New(rand.NewSource(1)))
	for b.Loop() {
		(&pauseTamer{}).Process(in)
	}
}
