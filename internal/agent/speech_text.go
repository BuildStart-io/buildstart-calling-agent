package agent

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// emotionTagRe matches audio tags such as "[laughs softly]" or "[pleased]" in agent text.
var emotionTagRe = regexp.MustCompile(`\[[^\[\]\n]{1,40}\]`)

const maxTagRunes = 42

// gluedRe matches an English word with a Sinhala ending written onto it, such as "messagesවලට".
var gluedRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+]*\p{Sinhala}[\p{Sinhala}\x{200c}\x{200d}]*`)

// The voice's pronunciation list knows these as they are.
var knownGlued = map[string]bool{"callsත්": true, "messagesත්": true, "packageත්": true}

// unglue separates the two, as people write it. The voice knows "messages" but not "messagesවලට".
func unglue(s string) string {
	i := strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Sinhala, r) })
	word, end := s[:i], s[i:]
	rs := []rune(end)
	switch {
	case knownGlued[strings.ToLower(word)+end]:
		return s
	case end == "ත්" && strings.HasSuffix(word, "s"):
		return word + " වලත්"
	case end == "ත්":
		return word + " එකත්"
	case unicode.IsMark(rs[0]) || (len(rs) == 2 && rs[1] == '\u0dca'): // a bare vowel sign or a single closing consonant
		return s
	}
	return word + " " + end
}

var (
	customersRe    = regexp.MustCompile(`(?i)\bcustomers +(ලා[\p{Sinhala}\x{200c}\x{200d}]*)`)
	customersEndRe = regexp.MustCompile(`(?i)\bcustomers *$`)
)

// The endings of "customers ලා". Other words begin with the same letters, such as "ලාභ" (profit).
var customersEndings = map[string]bool{
	"ලා": true, "ලාත්": true, "ලාම": true, "ලාද": true, "ලායි": true, "ලාව": true, "ලාවත්": true,
	"ලාට": true, "ලාටත්": true, "ලාටම": true, "ලාටද": true,
	"ලාගේ": true, "ලාගෙ": true, "ලාගේත්": true, "ලාගෙත්": true, "ලාගෙන්": true, "ලාගෙනුත්": true,
}

// joinCustomers writes "customers ලාට" as the one word කස්ටමර්ස්ලාට: written as two words, the voice often takes a breath
// between them and stresses the second. Only the voice gets this spelling. Text arrives word by word, so "customers" at the
// end waits (rest) for the word after it.
func joinCustomers(text string) (ready, rest string) {
	text = customersRe.ReplaceAllStringFunc(text, func(s string) string {
		if end := s[strings.LastIndexByte(s, ' ')+1:]; customersEndings[end] {
			return "කස්ටමර්ස්" + end
		}
		return s
	})
	if at := customersEndRe.FindStringIndex(text); at != nil {
		return text[:at[0]], text[at[0]:]
	}
	return text, ""
}

// speechCleaner turns the model's streamed text into text that can be spoken: no [tags], markdown, emoji or line breaks.
// Text is released at word ends, so a tag or word split over two pieces is handled whole. Nothing is released until there
// is a letter or digit to say.
type speechCleaner struct {
	buf     string
	started bool
}

func (c *speechCleaner) Push(delta string) string {
	c.buf += delta
	cut := strings.LastIndexFunc(c.buf, unicode.IsSpace)
	if cut < 0 {
		return ""
	}
	_, size := utf8.DecodeRuneInString(c.buf[cut:])
	cut += size
	if i := strings.LastIndexByte(c.buf[:cut], '['); i >= 0 && !strings.Contains(c.buf[i:cut], "]") && len([]rune(c.buf[i:])) < maxTagRunes {
		cut = i // a tag that isn't complete yet
	}
	return c.release(cut)
}

func (c *speechCleaner) Flush() string { return c.release(len(c.buf)) }

func (c *speechCleaner) release(n int) string {
	out := cleanSpeech(c.buf[:n])
	if !c.started && strings.IndexFunc(out, speakable) < 0 {
		if n == len(c.buf) && strings.TrimSpace(out) == "" {
			c.buf = ""
		}
		return "" // keep it: it belongs to the first word
	}
	c.started = true
	c.buf = c.buf[n:]
	return out
}

func speakable(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

func cleanSpeech(s string) string {
	s = emotionTagRe.ReplaceAllString(s, "")
	var b strings.Builder
	space := false
	for _, r := range s {
		switch {
		case r == ';': // pauses are written as people speak: full stops and commas
			r = '.'
		case r == '—' || r == '–' || r == '―':
			if space || b.Len() == 0 {
				continue
			}
			b.WriteString(", ")
			space = true
			continue
		case r == '*' || r == '#' || r == '`' || r == '_' || r == '~' || r == '|' || unicode.Is(unicode.So, r) || r == 0xFE0F:
			continue
		case (unicode.IsLetter(r) || unicode.IsMark(r)) && !unicode.In(r, unicode.Sinhala, unicode.Tamil, unicode.Latin, unicode.Common, unicode.Inherited):
			continue // the model now and then slips in a letter of another script
		case unicode.IsSpace(r):
			if !space {
				b.WriteByte(' ')
			}
			space = true
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return gluedRe.ReplaceAllStringFunc(b.String(), unglue)
}

// speechLanguage is the language of a reply from its letters: "si", "ta" or "en" ("" when there are none). Sinhala and Tamil
// sentences often carry English words, so a quarter of the letters is enough.
func speechLanguage(text string) string {
	var si, ta, all int
	for _, r := range text {
		if !unicode.IsLetter(r) {
			continue
		}
		all++
		switch {
		case r >= 0x0D80 && r <= 0x0DFF:
			si++
		case r >= 0x0B80 && r <= 0x0BFF:
			ta++
		}
	}
	switch {
	case all == 0:
		return ""
	case ta > si && ta*4 >= all:
		return "ta"
	case si*4 >= all:
		return "si"
	}
	return "en"
}
