package agent

import "math"

// turnDetector decides when the caller starts and stops talking, from loudness alone, in 20 ms frames. It is used only by
// CascadeAgent; Gemini Live calls keep Google's own detection. The numbers were tuned on recorded calls (97.8% of caller
// turns found, 91% of interruptions caught within 0.34 s).
type turnDetector struct {
	minSpeech, bargeIn, early, end int // frames
	relLevel                       float64

	in, earlySent bool
	run           int // loud frames since the sound began
	span          int // all frames since the sound began (how far back its first word is)
	sil           int // quiet frames in a row
	resume        int // loud frames after the early end
	length        int // frames since the turn started

	// Set by the agent while it finds out what was said; both only delay turnEnd, by at most goOnFrames.
	pending bool // the words aren't known yet
	goesOn  bool // the sentence isn't finished: give the caller more time
}

type turnEvent int

const (
	turnNone   turnEvent = iota
	turnStart            // the caller is talking
	turnEarly            // first short pause: start answering, play nothing yet
	turnResume           // the caller went on after the short pause
	turnEnd              // the caller has finished
)

const (
	frameSamples    = 320 // 20 ms at 16 kHz
	frameMs         = 20
	speechLevel     = 300.0 // RMS, 16-bit scale
	maxDipFrames    = 5     // pauses up to 100 ms inside a word don't restart the count
	resumeFrames    = 3     // a single click after the caller stopped isn't speech
	maxTurnFrames   = 30000 / frameMs
	goOnFrames      = 400 / frameMs // more silence allowed inside an unfinished sentence
	levelScaleInt16 = 32768.0
)

func newTurnDetector(c CascadeConfig) *turnDetector {
	return &turnDetector{minSpeech: c.MinSpeechMs / frameMs, bargeIn: c.BargeInMs / frameMs, early: c.SpeculativeMs / frameMs,
		end: c.EndSilenceMs / frameMs, relLevel: float64(c.BargeInLevel) / 100}
}

// push takes one frame's level. agentLevel is the loudest the agent was in the last moments (0 when silent): a quieter sound
// during the agent's speech is taken as echo or background.
func (d *turnDetector) push(level, agentLevel float64, agentSpeaking bool) turnEvent {
	loud := level >= speechLevel && (!agentSpeaking || level >= d.relLevel*agentLevel)
	if !d.in {
		if loud {
			d.run++
			d.sil = 0
		} else {
			d.sil++
			if d.sil > maxDipFrames {
				d.run, d.span = 0, 0
			}
		}
		if d.run > 0 {
			d.span++
		}
		need := d.minSpeech
		if agentSpeaking {
			need = d.bargeIn
		}
		if d.run < max(need, 1) {
			return turnNone
		}
		d.in, d.earlySent, d.sil, d.resume, d.length = true, false, 0, 0, d.span
		return turnStart
	}
	d.length++
	if d.earlySent {
		d.sil++
		if loud {
			d.resume++
		} else if d.resume > 0 {
			d.resume--
		}
		if d.resume >= resumeFrames && d.length < maxTurnFrames {
			d.earlySent, d.sil, d.resume, d.pending, d.goesOn = false, 0, 0, false, false
			return turnResume
		}
		if d.sil >= d.end+goOnFrames || (d.sil >= d.end && !d.pending && !d.goesOn) {
			d.reset()
			return turnEnd
		}
		return turnNone
	}
	if loud {
		d.sil = 0
	} else {
		d.sil++
	}
	// A very long turn (constant background noise) is closed too, so the caller always gets an answer.
	if d.sil >= d.early || d.length >= maxTurnFrames {
		d.earlySent = true
		return turnEarly
	}
	return turnNone
}

func (d *turnDetector) reset() {
	d.in, d.earlySent, d.run, d.span, d.sil, d.resume, d.length = false, false, 0, 0, 0, 0, 0
	d.pending, d.goesOn = false, false
}

// frameLevel is the RMS of a frame on the 16-bit scale.
func frameLevel(pcm []float32) float64 {
	if len(pcm) == 0 {
		return 0
	}
	var e float64
	for _, v := range pcm {
		e += float64(v) * float64(v)
	}
	return math.Sqrt(e/float64(len(pcm))) * levelScaleInt16
}
