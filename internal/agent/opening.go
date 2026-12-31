package agent

import (
	"strings"
	"time"
)

// The first seconds of a call, for agents with natural_opening: the caller picks up and says "hello" while she is greeting
// them, or says nothing because her greeting wasn't a question. A hello doesn't stop her greeting (starting it again sounded
// like a machine), and after a greeting that asks nothing she goes on by herself instead of waiting for the caller.

const (
	openingPauseSilent = 1000 * time.Millisecond // after the greeting; her next words take about a second more
	openingPauseHello  = 300 * time.Millisecond  // the caller already said hello during it
)

const openingCue = "The caller has said nothing after your opening line, or only hello. Don't wait for them: go straight on now with what comes next after your opening line, in the words your instructions or the sales playbook give for it. Don't greet again and don't say your name again."

// "Hello", "yes, tell me": words of someone who has just picked up.
var goOnWords = wordSet(`කියන්න කියන්නකෝ කියන්නකො சொல்லுங்க சொல்லுங்கள்`)

// goesOnByItself: r is a greeting that asks nothing, so she continues without an answer.
func (a *CascadeAgent) goesOnByItself(r *cascadeReply) bool {
	return a.cfg.NaturalOpening && r.greeting && !strings.HasSuffix(strings.TrimSpace(r.text), "?")
}

// helloOnly: during her opening the caller only said hello, or that she may go on. A "yes" to its question is no hello.
func (a *CascadeAgent) helloOnly(r *cascadeReply, text string) bool {
	if !a.cfg.NaturalOpening || !r.intro {
		return false
	}
	w := plainWords(text)
	if onlyWords(w, helloWords, politeWords) {
		return true
	}
	return a.goesOnByItself(r) && len(w) <= 5 && onlyWords(w, helloWords, politeWords, listeningWords, thinkingSounds, goOnWords)
}

func (a *CascadeAgent) noteHello() {
	a.helloOver = a.helloOver || (a.reply != nil && a.reply.greeting)
}

func (a *CascadeAgent) openingPause() time.Duration {
	if a.helloOver {
		return openingPauseHello
	}
	return openingPauseSilent
}

// goOnAfterGreeting says what comes after the greeting. If the caller talks before it is heard, their words are answered instead.
func (a *CascadeAgent) goOnAfterGreeting() {
	a.log.Info("cascade: going on after the greeting", "hello", a.helloOver)
	a.emitLine()
	r := a.newReply()
	r.intro = true
	a.reply = r
	a.think(r, a.history.messages(), openingCue)
	a.history.addReply(r)
	a.activate(r)
}
