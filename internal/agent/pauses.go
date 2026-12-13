package agent

import "math"

// pauseTamer shortens the pauses inside the agent's speech and softens the breath in them. The voice takes an audible breath
// of about 0.3 s in every pause and stops for about 0.6 s, which sounds tired on a phone. Speech itself is never changed.
//
// It works on a stream: the first 100 ms of a pause go out at once, the rest waits until the next word (or Flush). The voice
// arrives faster than it is played, so this adds no delay.
type pauseTamer struct {
	loud  float64   // running level of her speech
	part  []float32 // less than one frame
	quiet int       // samples in the current pause that were already sent
	held  []float32 // the rest of the current pause
}

const (
	tameFrame   = ttsSampleRate / 100       // 10 ms
	tameHead    = ttsSampleRate / 10        // sent at once: the end of the last word
	tameTail    = ttsSampleRate * 60 / 1000 // kept right before the next word, so that its first sound isn't cut
	tameFrom    = ttsSampleRate / 4         // pauses up to 250 ms stay as they are
	tameMost    = ttsSampleRate * 45 / 100  // no pause is longer than this
	tameKeep    = 0.4                       // how much is kept of what is longer than tameFrom: long pauses stay a bit longer
	tameQuiet   = 0.05                      // below this part of her speech level there are no words, only breath or silence
	tameBreath  = 0.3                       // level of what is left of the breath
	tameLoudest = 0.1                       // speed of following a louder voice, per frame
	tameFade    = 0.9995                    // and a softer one
)

func (p *pauseTamer) Process(pcm []float32) []float32 {
	p.part = append(p.part, pcm...)
	out := make([]float32, 0, len(p.part))
	n := 0
	for ; len(p.part)-n >= tameFrame; n += tameFrame {
		f := p.part[n : n+tameFrame]
		level := rms(f)
		if level > p.loud {
			p.loud += (level - p.loud) * tameLoudest
		} else if level >= p.loud*tameQuiet {
			p.loud *= tameFade
		}
		switch {
		case level >= p.loud*tameQuiet:
			out = append(p.endPause(out), f...)
		case p.quiet < tameHead:
			out = append(out, f...)
			p.quiet += tameFrame
		default:
			p.held = append(p.held, f...)
		}
	}
	p.part = append(p.part[:0], p.part[n:]...)
	return out
}

// newLine forgets the silence after the line before.
func (p *pauseTamer) newLine() { p.quiet, p.held, p.part = 0, p.held[:0], p.part[:0] }

// room is how much more of the current pause may be played.
func (p *pauseTamer) room() int {
	all := p.quiet + len(p.held)
	if all <= tameFrom {
		return len(p.held)
	}
	return max(0, min(tameMost, tameFrom+int(tameKeep*float64(all-tameFrom)))-p.quiet)
}

// endPause adds what is kept of a pause when the next word starts.
func (p *pauseTamer) endPause(out []float32) []float32 {
	held, room := p.held, p.room()
	short := p.quiet+len(held) <= tameFrom
	p.quiet, p.held = 0, p.held[:0]
	if short {
		return append(out, held...)
	}
	tail := min(tameTail, len(held))
	before := held[:len(held)-tail]
	if mid := min(room-tail, len(before)); mid > 0 {
		out = joinQuiet(out, before, quietest(before, mid))
	}
	for i, v := range held[len(held)-tail:] { // the breath fades out of the way and the first sound of the word is whole
		out = append(out, v*float32(tameBreath+(1-tameBreath)*float64(i)/float64(tail)))
	}
	return out
}

// joinQuiet adds the softened piece mid, which was cut out of the pause held.
func joinQuiet(out, held, mid []float32) []float32 {
	for i, v := range mid {
		v *= tameBreath
		if i < tameFrame && i < len(held) {
			w := float32(i) / tameFrame
			v = held[i]*(1-w) + v*w
		}
		out = append(out, v)
	}
	return out
}

// quietest is the part of x, n long, with the least sound in it.
func quietest(x []float32, n int) []float32 {
	var sum float64
	for _, v := range x[:n] {
		sum += float64(v) * float64(v)
	}
	best, at := sum, 0
	for i := n; i < len(x); i++ {
		sum += float64(x[i])*float64(x[i]) - float64(x[i-n])*float64(x[i-n])
		if sum < best {
			best, at = sum, i-n+1
		}
	}
	return x[at : at+n]
}

// Flush returns what is still waiting when no more audio comes for now. Of a long pause only the allowed part is played.
func (p *pauseTamer) Flush() []float32 {
	out := p.held[:min(len(p.held), p.room())]
	p.quiet += len(out)
	out = append(append([]float32(nil), out...), p.part...)
	p.held, p.part = p.held[:0], p.part[:0]
	return out
}

func rms(f []float32) float64 {
	var sum float64
	for _, v := range f {
		sum += float64(v) * float64(v)
	}
	return math.Sqrt(sum / float64(max(1, len(f))))
}
