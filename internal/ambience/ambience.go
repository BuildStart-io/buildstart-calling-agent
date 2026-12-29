// Package ambience is the soft office sound behind the agent's voice, so the line never feels silent. It is only added to
// the audio that goes out to the caller: hearing, thinking, turn-taking, the transcript and the recording don't know about it.
package ambience

import (
	"embed"
	"math/rand/v2"
)

// Both recordings are CC0 (freesound.org 636268 and 707881): 16 kHz mono, -30 dBFS, nothing above 4 kHz (so every second sample
// fits an 8 kHz line), and the end runs into the beginning.
//
//go:embed sounds/*.wav
var files embed.FS

var names = []string{"open-office", "waiting-room"}

const (
	rate      = 16000
	wavHeader = 44
	level     = 0.3 // -10.5 dB: about 22 dB below the voice, so she stays clear
	fadeIn    = 1.0 // seconds
)

var sounds = func() map[string][]byte {
	m := map[string][]byte{}
	for _, n := range names {
		b, err := files.ReadFile("sounds/" + n + ".wav")
		if err != nil || len(b) <= wavHeader+2*rate {
			panic("office sound missing: " + n)
		}
		m[n] = b[wavHeader:]
	}
	return m
}()

// Bed is the office sound of one call. Not safe for concurrent use. A nil Bed adds nothing.
type Bed struct {
	Name string
	pcm  []byte
	pos  int // next sample
	step int // 1 for 16 kHz audio, 2 for 8 kHz
	gain float32
	up   float32
}

// New picks one of the sounds and a place in it by chance. sampleRate is 16000, or 8000 for a phone line.
func New(sampleRate int) *Bed {
	n := names[rand.IntN(len(names))]
	b := &Bed{Name: n, pcm: sounds[n], step: max(1, rate/sampleRate), up: level / (fadeIn * float32(sampleRate))}
	b.pos = rand.IntN(b.len()/b.step) * b.step
	return b
}

func (b *Bed) len() int { return len(b.pcm) / 2 }

func (b *Bed) at(i int) float32 {
	return float32(int16(uint16(b.pcm[2*i])|uint16(b.pcm[2*i+1])<<8)) / 32768
}

// Mix adds the next part of the sound to a frame.
func (b *Bed) Mix(frame []float32) {
	if b == nil {
		return
	}
	for i := range frame {
		b.gain = min(level, b.gain+b.up)
		frame[i] = min(1, max(-1, frame[i]+b.at(b.pos)*b.gain))
		b.pos = (b.pos + b.step) % b.len()
	}
}
