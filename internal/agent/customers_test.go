package agent

import (
	"math/rand"
	"strings"
	"testing"
	"time"
)

// spokenAs is what the voice gets when text arrives in these pieces.
func spokenAs(pieces []string) (sent []string) {
	waiting := ""
	for _, p := range pieces {
		var ready string
		if ready, waiting = joinCustomers(waiting + p); ready != "" {
			sent = append(sent, ready)
		}
	}
	if waiting != "" {
		sent = append(sent, waiting)
	}
	return sent
}

func TestJoinCustomers(t *testing.T) {
	for in, want := range map[string]string{
		"කඩේට එන customers ලා මුලින්ම අහන්නේ මොනවද?": "කඩේට එන කස්ටමර්ස්ලා මුලින්ම අහන්නේ මොනවද?",
		"Customers ලාට කියන්න.":                      "කස්ටමර්ස්ලාට කියන්න.",
		"CUSTOMERS ලාගේ calls":                       "කස්ටමර්ස්ලාගේ calls",
		"customers ලාගෙන් එන calls, customers ලා.":   "කස්ටමර්ස්ලාගෙන් එන calls, කස්ටමර්ස්ලා.",
		"customers ලා, customers ලාටත්?":             "කස්ටමර්ස්ලා, කස්ටමර්ස්ලාටත්?",
		// everything else stays as it is
		"customers ලාභ ලබනවා":              "customers ලාභ ලබනවා",
		"customers ලාබෙට ගන්නවා":           "customers ලාබෙට ගන්නවා",
		"customers හොයාගන්න":               "customers හොයාගන්න",
		"customers, ලා":                    "customers, ලා",
		"customer ලා":                      "customer ලා",
		"අපේ customers":                    "අපේ customers",
		"අපේ customers.":                   "අපේ customers.",
		"customers customers ලා customers": "customers කස්ටමර්ස්ලා customers",
		"We help your customers.":          "We help your customers.",
		"வாடிக்கையாளர் customers வருவாங்க": "வாடிக்கையாளர் customers வருவாங்க",
		"": "",
	} {
		if got := strings.Join(spokenAs([]string{in}), ""); got != want {
			t.Errorf("whole %q: got %q", in, got)
		}
		if got := strings.Join(spokenAs(strings.SplitAfter(in, " ")), ""); got != want {
			t.Errorf("word by word %q: got %q", in, got)
		}
		for range 50 { // several words at a time
			var ps []string
			for _, w := range strings.SplitAfter(in, " ") {
				if len(ps) > 0 && rand.Intn(2) == 0 {
					ps[len(ps)-1] += w
				} else {
					ps = append(ps, w)
				}
			}
			if got := strings.Join(spokenAs(ps), ""); got != want {
				t.Fatalf("pieces %q: got %q", ps, got)
			}
		}
	}
	// Only "customers" waits; every other word goes out at once.
	if got := spokenAs([]string{"අපේ ", "customers ", "ලාට ", "කියන්න."}); strings.Join(got, "|") != "අපේ |කස්ටමර්ස්ලාට |කියන්න." {
		t.Errorf("sent %q", got)
	}
}

// On a call only the voice gets the joined word. The transcript and what the model sees next keep the model's own text,
// also when the model writes the word joined or ends on it.
func TestCustomersOnACall(t *testing.T) {
	f := newFakeChain(t)
	answers := [][]string{{"හරි, ", "customers ", "ලාට ", "කියන්න ", "පුළුවන්."}, {"හරි, ", "customersලාගේ ", "calls ", "එනවා."}, {"හරි, ", "අපේ ", "customers"}}
	spoken := []string{"හරි, කස්ටමර්ස්ලාට කියන්න පුළුවන්.", "හරි, කස්ටමර්ස්ලාගේ calls එනවා.", "හරි, අපේ customers"}
	written := []string{"හරි, customers ලාට කියන්න පුළුවන්.", "හරි, customers ලාගේ calls එනවා.", "හරි, අපේ customers"}
	f.brain = func(n int, _ map[string]any) fakeAnswer { return fakeAnswer{words: answers[min(n, 2)]} }
	c := newTestCall(t, f, nil)
	c.answer()
	for i := range answers {
		before := len(f.said())
		c.talk(600)
		c.quiet(1500)
		eventually(t, "answer", func() bool { return strings.TrimSpace(f.said()[before:]) == spoken[i] && !c.a.IsModelSpeaking() })
		eventually(t, "transcript", func() bool { l := c.lines(); return len(l) > 0 && strings.HasSuffix(l[len(l)-1], written[i]) })
	}
	time.Sleep(50 * time.Millisecond)
	req := f.request(2)
	all := ""
	for _, m := range req {
		if s, ok := m["content"].(string); ok && m["role"] == "assistant" {
			all += s + "\n"
		}
	}
	if !strings.Contains(all, written[0]) || !strings.Contains(all, written[1]) || strings.Contains(all, "කස්ටමර්ස්") {
		t.Errorf("the model sees %q", all)
	}
}
