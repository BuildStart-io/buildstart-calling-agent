package audio

import (
	"math"
	"sync"
)

// FrameRMS is the RMS level of a frame (int16 scale).
func FrameRMS(frame []int16) float64 {
	if len(frame) == 0 {
		return 0
	}
	var e float64
	for _, v := range frame {
		e += float64(v) * float64(v)
	}
	return math.Sqrt(e / float64(len(frame)))
}

// NoiseGate turns faint line hiss into digital silence before audio reaches Gemini.
// A WhatsApp phone app sends near-silence when the caller stops (noise suppression + DTX); a PSTN line
// can carry continuous hiss, which can stop Gemini's voice activity detection from ending the caller's
// turn. The threshold is FIXED and low (~ -44 dBFS): an adaptive floor can climb into speech level when
// the PBX suppresses silent packets, and then mutes the caller. Frames are 20 ms at 8 kHz.
// One gate per call; not concurrency-safe.
type NoiseGate struct {
	hold int
}

const (
	gateOpenRMS    = 200.0 // ~ -44 dBFS
	gateHoldFrames = 15    // keep open 300 ms after sound so word endings are not clipped
)

// Process returns the frame unchanged when it has sound, or zeros when it is only faint hiss.
func (g *NoiseGate) Process(frame []int16) []int16 {
	if FrameRMS(frame) > gateOpenRMS {
		g.hold = gateHoldFrames
		return frame
	}
	if g.hold > 0 {
		g.hold--
		return frame
	}
	return make([]int16, len(frame))
}

// EchoGuard stops the agent's own voice, returned by the phone line as echo, from being taken as the
// caller speaking (which makes Gemini interrupt itself). While the agent has spoken within the last
// echoWindow, a caller frame is passed only if it is clearly louder than the agent's recent output;
// otherwise it is replaced with silence. Outside agent speech it changes nothing.
// Far() is called from the RTP send loop and Near() from the RTP read loop.
type EchoGuard struct {
	mu   sync.Mutex
	ring [echoWindowFrames]float64 // agent RMS per 20 ms frame, most recent at pos-1
	pos  int
}

const (
	echoWindowFrames = 40   // 800 ms: covers network + handset echo delay
	echoAgentRMS     = 300  // agent counts as speaking above this level
	echoRatio        = 0.35 // caller must be within ~9 dB of the agent's level to count as barge-in
	echoMinBargeRMS  = 800  // and at least ~ -32 dBFS
)

// Far records one 20 ms frame sent to the line.
func (e *EchoGuard) Far(frame []int16) {
	r := FrameRMS(frame)
	e.mu.Lock()
	e.ring[e.pos%echoWindowFrames] = r
	e.pos++
	e.mu.Unlock()
}

// Near filters one 20 ms caller frame.
func (e *EchoGuard) Near(frame []int16) []int16 {
	e.mu.Lock()
	var ref float64
	for _, v := range e.ring {
		ref = math.Max(ref, v)
	}
	e.mu.Unlock()
	if ref < echoAgentRMS {
		return frame
	}
	if FrameRMS(frame) >= math.Max(echoMinBargeRMS, ref*echoRatio) {
		return frame
	}
	return make([]int16, len(frame))
}
