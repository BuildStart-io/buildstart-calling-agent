package agent

import (
	_ "embed"
	"slices"
	"strings"

	"wacalls/internal/voip/media"
)

// One sentence is never made fresh: what she says when she doesn't know an answer. When a reply begins with it, the caller
// hears this recording of Hasini, chosen by ear, and the rest of the reply follows in the normal voice. The Sinhala prompt
// (elevenlabs.sinhala_speech) has the same sentence. If the model changes a word, the normal voice says it.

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

// startsWithDontKnow returns where the sentence ends in text, or 0. maybe: text is only the beginning of it so far.
func startsWithDontKnow(text string) (end int, maybe bool) {
	for _, part := range strings.SplitAfter(text, " ") {
		end += len(part)
		w := plainWords(text[:end])
		maybe = false
		for _, way := range dontKnowWays {
			if len(w) <= len(way) && slices.Equal(way[:len(w)], w) {
				if len(w) == len(way) {
					return end, false
				}
				maybe = true
			}
		}
		if !maybe {
			return 0, false
		}
	}
	return 0, true
}

// onWords takes the model's words. The first ones of a round wait while they can still become the recorded sentence, which is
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
	end, maybe := startsWithDontKnow(r.opening)
	if maybe {
		return
	}
	words, r.opening = r.opening, ""
	if end > 0 {
		a.playDontKnow(r)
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

func (a *CascadeAgent) playDontKnow(r *cascadeReply) {
	if r.voice == nil && a.lang != "si" {
		a.setLanguage("si")
	}
	if r.text != "" && !strings.HasSuffix(r.text, " ") {
		r.text += " "
	}
	r.ownWords = true
	r.text += dontKnowLine + " "
	r.rounds[len(r.rounds)-1].text = dontKnowLine + " "
	a.log.Info("cascade: recorded line", "sound", "dont-know")
	r.recorded = dontKnowSound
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
