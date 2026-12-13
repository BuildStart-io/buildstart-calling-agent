// Package audio holds landline-only audio helpers: 8 kHz <-> 16 kHz resampling and a playout buffer.
// Samples are float32 in [-1, 1], the format GeminiLiveAgent uses (16 kHz in both directions).
package audio

import (
	"math"
	"sync"
)

// Int16ToFloat converts linear PCM to float32 in [-1, 1].
func Int16ToFloat(dst []float32, src []int16) []float32 {
	for _, s := range src {
		dst = append(dst, float32(s)/32768.0)
	}
	return dst
}

// FloatToInt16 converts float32 in [-1, 1] to linear PCM with clamping.
func FloatToInt16(dst []int16, src []float32) []int16 {
	for _, s := range src {
		switch {
		case s != s: // NaN
			dst = append(dst, 0)
		case s >= 1:
			dst = append(dst, math.MaxInt16)
		case s <= -1:
			dst = append(dst, math.MinInt16)
		default:
			dst = append(dst, int16(s*32767))
		}
	}
	return dst
}

// halfband is a 31-tap windowed-sinc low-pass at 0.45 * Nyquist of the 16 kHz stream (3.6 kHz),
// used as the interpolation filter (8k->16k) and the anti-alias filter (16k->8k).
var halfband = func() []float32 {
	const n = 31
	const fc = 3600.0 / 16000.0
	taps := make([]float32, n)
	var sum float64
	for i := 0; i < n; i++ {
		m := float64(i - (n-1)/2)
		var h float64
		if m == 0 {
			h = 2 * fc
		} else {
			h = math.Sin(2*math.Pi*fc*m) / (math.Pi * m)
		}
		w := 0.54 - 0.46*math.Cos(2*math.Pi*float64(i)/float64(n-1)) // Hamming
		taps[i] = float32(h * w)
		sum += h * w
	}
	for i := range taps {
		taps[i] = float32(float64(taps[i]) / sum)
	}
	return taps
}()

// fir is a stateful FIR filter over a 16 kHz stream.
type fir struct {
	hist []float32
}

func (f *fir) push(x float32) float32 {
	if f.hist == nil {
		f.hist = make([]float32, len(halfband))
	}
	copy(f.hist, f.hist[1:])
	f.hist[len(f.hist)-1] = x
	var y float32
	for i, t := range halfband {
		y += t * f.hist[i]
	}
	return y
}

// Upsampler converts 8 kHz to 16 kHz (zero-stuff + low-pass, gain 2). One per call direction; not concurrency-safe.
type Upsampler struct{ f fir }

func (u *Upsampler) Process(dst []float32, in []float32) []float32 {
	for _, s := range in {
		dst = append(dst, clamp(2*u.f.push(s)), clamp(2*u.f.push(0)))
	}
	return dst
}

// Downsampler converts 16 kHz to 8 kHz (low-pass + decimate by 2). One per call direction; not concurrency-safe.
type Downsampler struct {
	f   fir
	odd bool
}

func (d *Downsampler) Process(dst []float32, in []float32) []float32 {
	for _, s := range in {
		y := d.f.push(s)
		if !d.odd {
			dst = append(dst, y)
		}
		d.odd = !d.odd
	}
	return dst
}

func clamp(v float32) float32 {
	if v > 1 {
		return 1
	}
	if v < -1 {
		return -1
	}
	return v
}

// Playout buffers agent speech (8 kHz) and hands out fixed 20 ms frames for RTP.
// Gemini delivers audio in bursts faster than real time; RTP must go out every 20 ms.
type Playout struct {
	duckTo, duckNow float32 // see Duck
	mu              sync.Mutex
	buf             []float32
	max             int
}

// NewPlayout keeps at most maxSeconds of audio; older audio is dropped if the agent outruns the line.
func NewPlayout(maxSeconds int) *Playout { return &Playout{max: maxSeconds * 8000} }

func (p *Playout) Push(pcm8k []float32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.buf = append(p.buf, pcm8k...)
	if over := len(p.buf) - p.max; p.max > 0 && over > 0 {
		p.buf = append(p.buf[:0], p.buf[over:]...)
	}
}

// Flush drops queued speech (barge-in).
func (p *Playout) Flush() {
	p.mu.Lock()
	p.buf = p.buf[:0]
	p.mu.Unlock()
}

// Duck plays the speech softer (level below 1) or at full level again (1), changing over one frame. Never used: unchanged.
func (p *Playout) Duck(level float32) {
	p.mu.Lock()
	if p.duckTo == 0 {
		p.duckNow = 1
	}
	p.duckTo = level
	p.mu.Unlock()
}

// Frame returns the next n samples, padded with silence when the buffer runs short.
func (p *Playout) Frame(n int) []float32 {
	out := make([]float32, n)
	p.mu.Lock()
	k := copy(out, p.buf)
	p.buf = append(p.buf[:0], p.buf[k:]...)
	if p.duckTo != 0 && k > 0 && (p.duckTo != 1 || p.duckNow != 1) {
		step := (p.duckTo - p.duckNow) / float32(n)
		for i := range out[:k] {
			out[i] *= p.duckNow + step*float32(i+1)
		}
		p.duckNow = p.duckTo
	}
	p.mu.Unlock()
	return out
}

// Len is the number of queued samples.
func (p *Playout) Len() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.buf)
}
