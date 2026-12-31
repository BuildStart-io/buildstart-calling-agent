package agent

import (
	_ "embed"
	"slices"
	"strings"

	"wacalls/internal/voip/media"
)

// A few sentences are never made fresh. When a reply begins with one, the caller hears a recording of Hasini, chosen by ear,
// and the rest of the reply follows in the normal voice. If the model changes a word, the normal voice says it.

// recordedLine is one such sentence.
type recordedLine struct {
	name  string // for the log
	text  string // what the recording says
	sound []float32
	ways  [][]string // the wordings it is played for
}

var recordedLines = []*recordedLine{
	{"dont-know", dontKnowLine, dontKnowSound, dontKnowWays},
	{"ai-agent-details", detailsLine, detailsSound, detailsWays},
}

// What she says when she doesn't know an answer. The Sinhala prompt (elevenlabs.sinhala_speech) has the same sentence.
const dontKnowLine = "Sir, මට ඒක මේ වෙලාවේ හරියටම කියන්න අමාරුයි. මම team එකත් එක්ක කතා කරලා Sir ට call back කරන්නම්."

//go:embed lines/dont-know.wav
var dontKnowWav []byte

var dontKnowSound = media.PCMInt16LEToFloat32(dontKnowWav[wavHeader:]) // already at her speaking speed

// The sentence for a Sir, a Ma'am or neither: the recording, which says Sir, is played for everyone.
var dontKnowWays = func() (ways [][]string) {
	for _, first := range []string{"", "Sir ", "සර් ", "Ma'am ", "Madam ", "මැඩම් "} {
		for _, to := range []string{"ඔයාට", "Sir ට", "සර් ට", "සර්ට", "Ma'am ට", "Madam ට", "මැඩම් ට", "මැඩම්ට"} {
			ways = append(ways, plainWords(first+"මට ඒක මේ වෙලාවේ හරියටම කියන්න අමාරුයි මම team එකත් එක්ක කතා කරලා "+to+" call back කරන්නම්"))
		}
	}
	return ways
}()

// What BuildStart's own agent says right after her greeting (Step 1.1 of its sales playbook). Made word by word, it had breaks
// in the wrong places.
const detailsLine = "අපේ AI calling agent එක ගැන විස්තර දැනගන්නද Sir call කරේ?"

//go:embed lines/ai-agent-details.wav
var detailsWav []byte

var detailsSound = media.PCMInt16LEToFloat32(detailsWav[wavHeader:]) // already at her speaking speed

var detailsWays = func() (ways [][]string) {
	for _, ai := range []string{"AI", "ඒඅයි", "ඒ අයි"} {
		for _, sir := range []string{"Sir", "සර්"} {
			for _, did := range []string{"කරේ", "කළේ", "කලේ"} {
				ways = append(ways, plainWords("අපේ "+ai+" calling agent එක ගැන විස්තර දැනගන්නද "+sir+" call "+did))
			}
		}
	}
	return ways
}()

// The greeting of BuildStart's own agent when it calls a customer back. It is played for exactly this text, so a new greeting
// is said by the normal voice until it has a recording of its own.
const greetingLine = "හෙලෝ Sir, මම Buildstart එකෙන් Hasini. Sir දැන් ගත්ත call එකට call back කරේ."

//go:embed lines/callback-greeting.wav
var greetingWav []byte

var greetingSound = media.PCMInt16LEToFloat32(greetingWav[wavHeader:]) // already at her speaking speed

// recordedGreeting returns the recording of a greeting, or nil.
func recordedGreeting(voiceID, text string) []float32 {
	if voiceID == fillerVoice && strings.TrimSpace(text) == greetingLine {
		return greetingSound
	}
	return nil
}

// startsWithRecorded returns the recorded sentence that text begins with and where it ends, or nil. maybe: text is only the
// beginning of one so far.
func startsWithRecorded(text string) (line *recordedLine, end int, maybe bool) {
	for _, part := range strings.SplitAfter(text, " ") {
		end += len(part)
		w := plainWords(text[:end])
		maybe = false
		for _, l := range recordedLines {
			for _, way := range l.ways {
				if len(w) <= len(way) && slices.Equal(way[:len(w)], w) {
					if len(w) == len(way) {
						return l, end, false
					}
					maybe = true
				}
			}
		}
		if !maybe {
			return nil, 0, false
		}
	}
	return nil, 0, true
}

// onWords takes the model's words. The first ones of a round wait while they can still become a recorded sentence, which is
// one word for nearly every reply.
func (a *CascadeAgent) onWords(r *cascadeReply, words string) {
	if words == "" { // only a part of a word has come
		return
	}
	// Only when everything said before has already arrived from the voice: the recording must not overtake it.
	if a.tts.voiceID != fillerVoice || r.rounds[len(r.rounds)-1].text != "" || r.open > 0 || len(r.held) > 0 || len(r.recorded) > 0 {
		words, r.opening = r.opening+words, ""
		a.addWords(r, words)
		return
	}
	r.opening += words
	line, end, maybe := startsWithRecorded(r.opening)
	if maybe {
		return
	}
	words, r.opening = r.opening, ""
	if line != nil {
		a.playRecorded(r, line)
		words = words[end:]
	}
	a.addWords(r, words)
}

// noMoreWords: the model has finished, so words that still wait are said as they are.
func (a *CascadeAgent) noMoreWords(r *cascadeReply) {
	words := r.opening
	r.opening = ""
	a.addWords(r, words)
}

func (a *CascadeAgent) playRecorded(r *cascadeReply, l *recordedLine) {
	if r.voice == nil && a.lang != "si" {
		a.setLanguage("si")
	}
	if r.text != "" && !strings.HasSuffix(r.text, " ") {
		r.text += " "
	}
	r.ownWords = true
	r.text += l.text + " "
	r.rounds[len(r.rounds)-1].text = l.text + " "
	a.log.Info("cascade: recorded line", "sound", l.name)
	r.recorded = l.sound
	if r.active && !r.hold {
		a.releaseRecorded(r)
	}
	a.syncLine(r)
}

// releaseRecorded sends the recording to the caller: mastered like all of her voice, but not made faster again.
func (a *CascadeAgent) releaseRecorded(r *cascadeReply) {
	if len(r.recorded) == 0 {
		return
	}
	a.feedRest()
	pcm := a.dsp.Process(r.recorded)
	r.recorded = nil
	a.feed(r, pcm)
}
