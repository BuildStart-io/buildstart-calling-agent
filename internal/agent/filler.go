package agent

import (
	"embed"
	"math/rand/v2"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"wacalls/internal/voip/media"
)

// Short sounds ("හ්ම්") that CascadeAgent makes while its answer is still being thought up, so the line isn't silent. They are
// fixed recordings of Hasini, chosen by ear. They are not part of the answer: the model, the transcript and the reply times
// don't know about them, and one never plays once the answer's first word is there. The first thing she says after the greeting
// never has one.

const (
	fillerVoice   = "OOT6r1he50Xkl4nLse5K" // Hasini: another voice must not hum with hers
	fillerAfter   = 900 * time.Millisecond // since the caller's last sound
	fillerLatest  = 1500 * time.Millisecond
	fillerPercent = 70 // of the turns that a sound fits; FILLER_PERCENT in the environment changes it (0 = off)
	fillerNotLast = 2  // a sound isn't used again until this many others were
)

//go:embed fillers/*.wav
var fillerFiles embed.FS

// The sounds for each kind of turn, only "hm" and "mm": an "ආ" was too much. Every kind needs more than fillerNotLast.
var (
	// The caller asked something: she is thinking.
	fillersThinking = []string{"12-mm-calm", "21-hm-mid", "23-hmm-mid", "24-mmm-mid"}
	// The caller told her something: she is following.
	fillersListening = []string{"12-mm-calm", "21-hm-mid", "23-hmm-mid", "24-mmm-mid", "26-hm-hm-mid"}
	// A "no", "later", a sentence that breaks off.
	fillersPausing = []string{"12-mm-calm", "21-hm-mid", "23-hmm-mid", "24-mmm-mid"}
	// A problem: only sounds that are never wrong.
	fillersTrouble = []string{"12-mm-calm", "21-hm-mid", "23-hmm-mid", "24-mmm-mid"}
)

var fillerSounds = func() map[string][]float32 {
	m := map[string][]float32{}
	for _, name := range slices.Concat(fillersThinking, fillersListening, fillersPausing, fillersTrouble) {
		b, err := fillerFiles.ReadFile("fillers/" + name + ".wav")
		if err != nil || len(b) <= wavHeader {
			panic("filler sound missing: " + name)
		}
		m[name] = media.PCMInt16LEToFloat32(b[wavHeader:])
	}
	return m
}()

const wavHeader = 44

var (
	helloWords  = wordSet(`හලෝ හෙලෝ හායි ஹலோ ஹாய் வணக்கம் hello hi hey`)
	thanksWords = wordSet(`ස්තූතියි ස්තුතියි ස්තූති ස්තුති තෑන්ක්ස් තෑන්ක් තෑන්ක්යූ තැන්ක්ස් තැන්ක්යූ බායි බයි ආයුබෝවන් நன்றி தேங்க்ஸ் பை thanks thank bye goodbye`)
	troubleWord = regexp.MustCompile(`(?i)අවුල|ප්රශ්න|නරක|කරදර|වැරදි|වැරද්ද|තරහ|කැඩ|පරක්කු|බොරු|හොඳ නෑ|හොඳ නැ|பிரச்ச|மோசம|தப்பு|கோபம|\b(problem|issue|complain|complaint|bad|wrong|worst|angry|refund|broken|late|scam|expensive)`)
)

// fillersFor picks the sounds that fit what the caller said; nil when silence is better: after a bare "yes", "ok" or "hello"
// a sound is odd, and nobody hums at a thank-you or goodbye.
func fillersFor(text string) []string {
	text = strings.TrimSpace(noJoiners(text))
	w := plainWords(text)
	if len(w) == 0 || onlyWords(w, listeningWords, politeWords, thinkingSounds, helloWords) {
		return nil
	}
	if troubleWord.MatchString(text) {
		return fillersTrouble
	}
	if strings.HasSuffix(text, "?") || strings.HasSuffix(w[len(w)-1], "ද") || askingWords.MatchString(text) {
		return fillersThinking
	}
	if slices.ContainsFunc(w, func(s string) bool { return thanksWords[s] }) {
		return nil
	}
	if unfinished(text) || closingWords.MatchString(text) {
		return fillersPausing
	}
	return fillersListening
}

func fillerChance(voiceID string) int {
	if voiceID != fillerVoice {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("FILLER_PERCENT"))); err == nil {
		return n
	}
	return fillerPercent
}

// fillSilence plays one sound if the caller has finished and the answer has no words yet. Each answer gets one chance.
func (a *CascadeAgent) fillSilence(now time.Time) {
	r := a.reply
	if r == nil || r.fillers == nil || now.Sub(r.lastLoud) < fillerAfter || !r.active || r.hold || a.turn != nil || a.unsure {
		return
	}
	fits := r.fillers
	r.fillers = nil
	if r.done || r.text != "" || !r.firstWord.IsZero() || now.Sub(r.lastLoud) > fillerLatest || a.playing() || rand.IntN(100) >= a.fillerChance {
		return
	}
	fits = slices.DeleteFunc(slices.Clone(fits), func(s string) bool { return slices.Contains(a.fillersUsed, s) })
	name := fits[rand.IntN(len(fits))]
	a.fillersUsed = append(a.fillersUsed, name)
	if len(a.fillersUsed) > fillerNotLast {
		a.fillersUsed = a.fillersUsed[1:]
	}
	pcm := slices.Clone(fillerSounds[name])
	a.mu.Lock()
	for i := 0; i < len(pcm); i += frameSamples {
		at := now.Add(time.Duration(i) * time.Second / ttsSampleRate)
		a.levels = append(a.levels, outLevel{at, frameLevel(pcm[i:min(len(pcm), i+frameSamples)])})
	}
	a.playUntil = now.Add(time.Duration(len(pcm)) * time.Second / ttsSampleRate) // the answer starts after it
	a.fillerEnd = a.playUntil
	a.stats.fillers++
	a.mu.Unlock()
	a.log.Info("cascade: filler", "sound", name, "after_ms", now.Sub(r.lastLoud).Milliseconds())
	if a.FeedAudio != nil {
		a.FeedAudio(pcm)
	}
}

// stopFiller ends a sound that is still playing because the caller talks again. Nothing of the answer was heard yet, so the
// caller isn't talking over her.
func (a *CascadeAgent) stopFiller(now time.Time) bool {
	a.mu.Lock()
	on := a.fillerEnd.After(now)
	a.mu.Unlock()
	if on {
		a.interrupt()
	}
	return on
}
