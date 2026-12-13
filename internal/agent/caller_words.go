package agent

import (
	"regexp"
	"strings"
	"unicode"
)

// What a few words from the caller mean for the conversation (CascadeAgent only): are they just listening along, are they
// in the middle of a sentence, or do they want to say something? On any doubt the words count as real speech.

func wordSet(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[noJoiners(w)] = true
	}
	return m
}

var (
	// "Yes", "ok", "mm": said while listening. "නෑ", "හලෝ" and everything else is real speech.
	listeningWords = wordSet(`ඔව් ඔවු ඔව ඔව්ව් ආව් ආ ආහ් අහ් අහා ආහා ආආ හ්ම් හ්ම්ම් හ්ම්ම්ම් ම් ම්ම් ම්හ්ම් හා හරි හරිහරි එහෙමද ඔකේ ඕකේ ඕකෙ ඔකෙ
		ஆமா ஆமாம் சரி ஓகே ம் ம்ம் ஆ அப்படியா
		yes yeah yep yah ok okay k hmm hm mm mmm mhm uhhuh aha ah oh right`)
	politeWords = wordSet(`මිස් මැඩම් සර් නංගි අක්කේ miss madam maam sir மேடம் சார்`)
	// Sounds of someone thinking.
	thinkingSounds = wordSet(`අ අඅ ඒඒ uh um umm er erm eh அ`)
	// Words that only open a sentence. Alone they say nothing yet.
	openingWords = wordSet(`මගේ මට මම මං මේ මේකේ මේකෙ ඒ ඒකේ ඒකෙ අර ඔයා ඔයාගේ ඔයාලා ඔයාලගේ අපි අපිට අපේ දැන් මුලින්ම එහෙම
		என் எனக்கு நான் நாங்க எங்க இந்த அந்த ஒரு
		i my we our the a this your`)
	// Words after which a sentence goes on.
	joiningWords = wordSet(`එතකොට එහෙනම් හැබැයි ඒත් ඉතින් ඉතිං නැත්නම් නැත්තම් නැත්තං සහ කියන්නේ
		அப்ப அப்போ ஆனா ஆனால் அப்புறம்
		and so but or because`)
)

// plainWords are the words without punctuation and invisible joiners, in lower case.
func plainWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(strings.ReplaceAll(noJoiners(text), "'", "")), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r)
	})
}

func onlyWords(words []string, sets ...map[string]bool) bool {
	for _, w := range words {
		known := false
		for _, s := range sets {
			known = known || s[w]
		}
		if !known {
			return false
		}
	}
	return len(words) > 0
}

// justListening: the caller only agreed along or began a sentence without going on. Said while the agent speaks, this is no
// reason to drop her sentence.
func justListening(text string) bool {
	w := plainWords(text)
	return len(w) <= 5 && onlyWords(w, listeningWords, politeWords, thinkingSounds, openingWords)
}

// unfinished: the caller paused, but the sentence surely goes on.
func unfinished(text string) bool {
	text = strings.TrimSpace(text)
	w := plainWords(text)
	if len(w) == 0 || strings.HasSuffix(text, "?") {
		return false
	}
	last := w[len(w)-1]
	if joiningWords[last] || thinkingSounds[last] || strings.HasSuffix(text, ",") {
		return true
	}
	return onlyWords(w, listeningWords, thinkingSounds, openingWords) && !onlyWords(w, listeningWords)
}

// askingWords ask for more than a yes or no.
var askingWords = regexp.MustCompile(`(?i)මොක|මොන|කීය|කොච්චර|කොහොම|කවද|කොහේ|කොහෙ|කවුද|කාගේ|ඇයි|කොයි|எத்தன|என்ன|எப்ப|எப்படி|எங்க|யார்|எவ்வளவு|\b(what|how|when|where|which|who|why)\b`)

// yesWouldAnswer: the agent was already in the middle of a closing yes-or-no question when the caller came in (heard is how
// many characters they had heard), so a short "yes" is their answer.
func yesWouldAnswer(line string, heard int) bool {
	line = strings.TrimSpace(line)
	if !strings.HasSuffix(line, "?") {
		return false
	}
	rs := []rune(strings.TrimRight(line, "? "))
	start := 0
	for i, r := range rs {
		if r == '.' || r == '!' || r == '?' || r == '…' {
			start = i + 1
		}
	}
	return heard > start && !askingWords.MatchString(noJoiners(string(rs[start:])))
}

// splitAtWord divides a line at the last whole word within its first n characters.
func splitAtWord(text string, n int) (before, after string) {
	rs := []rune(text)
	if n >= len(rs) {
		return text, ""
	}
	n = max(n, 0)
	for n > 0 && !unicode.IsSpace(rs[n-1]) {
		n--
	}
	return string(rs[:n]), strings.TrimSpace(string(rs[n:]))
}
