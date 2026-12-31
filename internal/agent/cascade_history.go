package agent

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// llmRound is one answer of the model inside a reply: words, and the tools it used. A reply that uses a tool has a second
// round, where the model continues with the result.
type llmRound struct {
	text    string
	calls   []llmCall
	results []string // JSON, filled in when the tool has finished
	ran     bool     // the tools were started
}

// historyItem is a caller line, a note to the model, or one of the agent's replies.
type historyItem struct {
	role  string // "user" or "system"; "" for a reply
	text  string
	reply *cascadeReply
}

type callHistory struct{ items []historyItem }

func (h *callHistory) add(role, text string) {
	h.items = append(h.items, historyItem{role: role, text: text})
}
func (h *callHistory) addReply(r *cascadeReply) { h.items = append(h.items, historyItem{reply: r}) }
func (h *callHistory) callerSpoke() bool {
	return slices.ContainsFunc(h.items, func(it historyItem) bool { return it.role == "user" && !strings.HasPrefix(it.text, "[") })
}

// pastGreeting: the caller has heard something from the agent besides the greeting, which is always the first reply.
func (h *callHistory) pastGreeting() bool {
	greeting := true
	for _, it := range h.items {
		if r := it.reply; r != nil {
			if !greeting && r.text != "" && (!r.cut || r.heardRunes > 0) {
				return true
			}
			greeting = false
		}
	}
	return false
}

func (h *callHistory) messages() []map[string]any {
	var out []map[string]any
	for _, it := range h.items {
		if it.reply != nil {
			out = append(out, it.reply.messages()...)
			continue
		}
		out = append(out, map[string]any{"role": it.role, "content": it.text})
	}
	return out
}

// messages renders a reply as the model should remember it: only the words the caller heard, and every tool that ran with
// its result (without them the model repeats the same tool).
func (r *cascadeReply) messages() []map[string]any {
	left := -1 // everything
	if r.cut {
		left = r.heardRunes
	}
	var out []map[string]any
	for i := range r.rounds {
		rd := &r.rounds[i]
		text := strings.TrimSpace(rd.text)
		if left >= 0 {
			n := runeCount(rd.text)
			if n > left {
				text = cutAtWord(rd.text, left)
			}
			left = max(0, left-n)
		}
		msg := map[string]any{"role": "assistant", "content": text}
		if rd.ran {
			var calls []map[string]any
			for _, c := range rd.calls {
				args := toolArgs(c.Args)
				if _, ok := args[sayField]; ok { // the same words twice would teach the model to repeat itself
					args[sayField], msg["content"] = text, ""
					text = ""
				}
				raw, _ := json.Marshal(args)
				calls = append(calls, map[string]any{"id": c.ID, "type": "function", "function": map[string]any{"name": c.Name, "arguments": string(raw)}})
			}
			msg["tool_calls"] = calls
		} else if text == "" { // nothing was heard of it
			continue
		}
		out = append(out, msg)
		if rd.ran {
			for k, c := range rd.calls {
				res := rd.results[k]
				if res == "" {
					res = `{"status":"still running"}`
				}
				out = append(out, map[string]any{"role": "tool", "tool_call_id": c.ID, "content": res})
			}
		}
	}
	return out
}

// cutAtWord keeps the first n characters, ending at a whole word, and marks the line as interrupted.
func cutAtWord(text string, n int) string {
	before, after := splitAtWord(text, n)
	s := strings.TrimSpace(before)
	if s == "" || after == "" {
		return s
	}
	return s + " …"
}

func toolArgs(raw string) map[string]any {
	args := map[string]any{}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &args)
	}
	if v, ok := args["say"]; ok && args[sayField] == nil { // the instructions may still call it that
		args[sayField] = v
		delete(args, "say")
	}
	return args
}

// recordOnlyTools just save something. When the agent has already said its reply, it doesn't need their result to go on.
var recordOnlyTools = map[string]bool{"capture_lead": true, "record_campaign_outcome": true, "mark_do_not_contact": true, "end_call": true}

// lookupTools take a moment to find something out for the caller.
var lookupTools = map[string]bool{"search_knowledge": true, "check_availability": true, "find_my_bookings": true, "quote_order": true}

// Closing words at the very end of a line. "வணக்கம்" and "සුබ උදෑසනක්" also greet, so a question never counts as a goodbye.
var goodbyeEnd = regexp.MustCompile(`(?i)(සුබ (දවසක්|දවසක් වේවා|හවසක්|සන්ධ්යාවක්|සැන්දෑවක්|රාත්රියක්)|ආයුබෝවන්|இனிய நாள்|நல்ல நாளாக (இருக்கட்டும்|அமையட்டும்)|வணக்கம்|\b(good ?bye|bye|bye bye|have a (good|nice|great|lovely) (day|evening|night|one)))[\s.!,…]*$`)

func saidGoodbye(text string) bool {
	return !strings.Contains(text, "?") && goodbyeEnd.MatchString(strings.TrimSpace(noJoiners(text)))
}

// noJoiners removes the invisible joiners that Sinhala words are written with or without.
func noJoiners(s string) string {
	return strings.NewReplacer("\u200d", "", "\u200c", "").Replace(s)
}

// Words with which a caller may really be finishing: goodbye, thanks, no, later, busy, enough, "I'll look and tell you".
var closingWords = regexp.MustCompile(`(?i)ස්තූති|ස්තුති|තෑන්ක්|බායි|බයි|තියන|තියල|කට් |පස්සෙ|පස්සේ|පසුව|බිසි|වැඩ|එපා|නෑ|නැහැ|නැත|නෙ?වෙයි|එච්චර|ඇති|සුබ|ආයුබෝ|හෙට|නවත්ත|නවතින|න්නම්|න්නං|நன்றி|தேங்க்|வேண்டாம்|வேணாம்|இல்ல|அப்புறம்|பிறகு|போதும்|பை|பிஸி|நாளை|வைக்க|சொல்றேன்|சொல்லுறேன்|பார்க்கிறேன்|பாக்குறேன்|கூப்பிடுறேன்|\b(thank|thanks|bye|goodbye|no|not|nope|don'?t|stop|later|busy|enough|nothing|tomorrow|that'?s (all|it)|i'?ll|i will|let me|call you|get back)\b`)

// After "anything else?" every short answer may be the last one.
var anythingElse = regexp.MustCompile(`(?i)වෙන (මොන|මුකුත්|දේ|ප්ර)|වෙනත්|තව|வேற|வேறு|\b(else|more|other)\b`)

// looksMisheard: the agent asked a question (or was cut off by half a sentence), and what was heard has no sign of a goodbye.
// The model sometimes takes such a line as the end of the call and hangs up on an interested caller. Once something was arranged in
// this call (a callback, an order, a handoff…), a short "yes" may well be the end.
func looksMisheard(messages []map[string]any) bool {
	i := len(messages) - 1
	var heard []string
	for ; i >= 0 && messages[i]["role"] == "user"; i-- {
		s, _ := messages[i]["content"].(string)
		heard = append(heard, s)
	}
	said := strings.Join(heard, " ")
	if len(heard) == 0 || i < 0 || messages[i]["role"] == "system" || strings.HasPrefix(said, "[") || closingWords.MatchString(noJoiners(said)) {
		return false
	}
	asked := ""
	for k := i; k >= 0; k-- {
		calls, _ := messages[k]["tool_calls"].([]map[string]any)
		for _, c := range calls {
			f, _ := c["function"].(map[string]any)
			name, _ := f["name"].(string)
			if name != "capture_lead" && !lookupTools[name] {
				return false
			}
			if args, _ := f["arguments"].(string); asked == "" && k >= i-len(calls) {
				asked, _ = toolArgs(args)[sayField].(string)
			}
		}
		if s, _ := messages[k]["content"].(string); asked == "" && messages[k]["role"] == "assistant" {
			asked = s
		}
		if messages[k]["role"] == "user" && asked == "" {
			return false
		}
	}
	asked = strings.TrimSpace(noJoiners(asked))
	if strings.HasSuffix(asked, "…") {
		return unfinished(said) && !strings.Contains(said, "එහෙන") // "හරි එහෙනම්" is how people finish
	}
	return strings.HasSuffix(asked, "?") && !anythingElse.MatchString(asked[strings.LastIndexAny(strings.TrimRight(asked, "?"), ".!?")+1:])
}

type fixedLines struct{ wait, look, bye string }

// Short lines for the moments when the model uses a tool without saying anything.
var cannedLines = map[string]fixedLines{
	"si": {"හරි, පොඩ්ඩක් ඉන්න.", "පොඩ්ඩක් ඉන්න, මම බලන්නම්.", "බොහොම ස්තූතියි. සුබ දවසක්!"},
	"ta": {"சரி, ஒரு நிமிஷம்.", "ஒரு நிமிஷம், பார்த்து சொல்றேன்.", "ரொம்ப நன்றி. வணக்கம்!"},
	"en": {"Okay, one moment please.", "One moment, let me check.", "Thank you so much. Goodbye!"},
}

func linesFor(lang string) fixedLines {
	if l, ok := cannedLines[lang]; ok {
		return l
	}
	return cannedLines["en"]
}

// missedCue tells the model what the caller didn't hear, for its answer to the interruption only: without it, a price or an
// answer that was cut off is lost. Very short rests aren't worth it.
func missedCue(rest string) string {
	if runeCount(rest) < 12 {
		return ""
	}
	if rs := []rune(rest); len(rs) > 300 {
		rest = string(rs[:300])
	}
	return "The caller started talking before your last line was finished and did not hear this part: \"" + rest + "\". First answer what they just said. Then, in this same reply, also give them what they missed if it was a price, an amount or the answer to something they asked, in your own natural words. Leave it out only if it was small talk or a question, or if they want to stop."
}

var saysSir = regexp.MustCompile(`(?i)\bsir\b|(^|[^\p{Sinhala}])සර්([^\p{Sinhala}]|$)`)
var saysMadam = regexp.MustCompile(`(?i)\b(ma['’]?am|madam)\b|මැඩම්`)

// addressNote: a caller who was greeted as Sir or Ma'am is addressed like that for the whole call. The model forgets it
// unless it is said next to the conversation. Empty when the opening line uses neither, or both.
func addressNote(greeting string) string {
	greeting = noJoiners(greeting)
	word, other, who := "Sir", "Ma'am", "a woman"
	switch sir, madam := saysSir.MatchString(greeting), saysMadam.MatchString(greeting); {
	case sir == madam:
		return ""
	case madam:
		word, other, who = "Ma'am", "Sir", "a man"
	}
	return "\n\nHOW TO ADDRESS THIS CALLER\nYour opening line called them " + word + ". Keep calling them \"" + word + "\" in your replies, about every second one, the way people in Sri Lanka politely do on the phone. If they say they are " + who + " or ask for " + other + ", say \"" + other + "\" from then on."
}
