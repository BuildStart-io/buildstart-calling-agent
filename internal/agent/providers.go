package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Which provider runs GPT Terra fastest changes during the day. Providers keeps the fastest one first:
//
//   - Four times a day every provider answers the same moments of real calls. If another one is clearly faster, new calls use it
//     from two minutes after the test began; a call in progress keeps its order.
//   - Slow spells come between the tests, so real replies are watched too: when 3 of the last 5 start late, the provider is set
//     aside for half an hour, at once and for every call.
//
// Every test, every change and every provider that was set aside is also written to a history file (see history), which is never
// cleared: the server's log only goes back some weeks.
//
// A nil *Providers works: it gives the standard order and watches nothing.
type Providers struct {
	log  *slog.Logger
	file string
	key  string
	base string
	http *http.Client
	now  func() time.Time

	mu     sync.Mutex
	state  providerState
	dirty  bool
	recent map[string][]bool    // per provider: were its last replies late?
	aside  map[string]asideTime // providers set aside by the watch
	noted  time.Time            // the test time for which "nothing to test with" was logged
}

// providerState is kept in a file, so that a restart changes nothing.
type providerState struct {
	Order    []string               `json:"order"`
	LastTest time.Time              `json:"last_test"` // the test time (8, 14, 19 or 22 o'clock) that was done last
	Results  []providerResult       `json:"results"`
	Real     map[string]realReplies `json:"real"` // real calls since the last test
	Samples  []*sampleSet           `json:"samples"`
}

// realReplies counts the replies of real calls for which a provider was asked first.
type realReplies struct {
	Replies int `json:"replies"`
	Late    int `json:"late"`
}

// providerEvent is a line of the history file.
type providerEvent struct {
	At    string `json:"at"`    // Sri Lanka time
	Event string `json:"event"` // "test", "set aside" or "back"

	// test
	For       string                 `json:"for,omitempty"` // its fixed time
	TookS     int                    `json:"took_s,omitempty"`
	Prompt    string                 `json:"prompt,omitempty"` // which prompt: tests with different ones can't be compared in ms
	Changed   *bool                  `json:"changed,omitempty"`
	Before    []string               `json:"before,omitempty"`
	After     []string               `json:"after,omitempty"`
	Why       string                 `json:"why,omitempty"`
	Results   []providerResult       `json:"results,omitempty"`
	RealCalls map[string]realReplies `json:"real_calls_since_last_test,omitempty"`

	// set aside, back
	Provider string `json:"provider,omitempty"`
	Until    string `json:"until,omitempty"`
}

type asideTime struct{ since, until time.Time }

// sampleSet is one agent's prompt with moments of its real calls: the conversation up to something the caller said.
type sampleSet struct {
	ID      string            `json:"id"`
	Model   string            `json:"model"`
	Effort  string            `json:"effort"`
	System  string            `json:"system"`
	Tools   json.RawMessage   `json:"tools"`
	Moments []json.RawMessage `json:"moments"` // oldest first
	Used    time.Time         `json:"used"`
}

// providerResult is the time until the first words were ready, in milliseconds.
type providerResult struct {
	Provider string `json:"provider"`
	Median   int    `json:"median_ms"`
	Average  int    `json:"average_ms"`
	Score    int    `json:"score_ms"` // between the two: one very slow answer counts, but doesn't decide
	Answers  int    `json:"answers"`
	Errors   int    `json:"errors"`

	Times     []int   `json:"times_ms,omitempty"` // every answer in the order it was asked; -1 is an error
	CachedPct int     `json:"cached_pct"`         // share of the prompt that the provider remembered
	CostUSD   float64 `json:"cost_usd"`
	LastError string  `json:"last_error,omitempty"`
}

func (r providerResult) usable() bool { return r.Answers > 0 && r.Errors*5 <= r.Answers+r.Errors }

const (
	testedModel     = "openai/gpt-6.1-terra"
	testRounds      = 20
	testMinMoments  = 5
	testMinRounds   = 10
	testChangeAfter = 2 * time.Minute
	testMaxTime     = 95 * time.Second // so that the change is on time
	testAnswerMax   = 6 * time.Second  // later, or an error, counts as this
	testClearlyMs   = 100              // smaller differences are chance, and nobody hears them

	watchReplies = 5
	watchLate    = 3
	watchAside   = 30 * time.Minute

	sampleSets    = 4
	sampleMoments = 40
)

var (
	testHours = []int{8, 14, 19, 22} // Sri Lanka time
	sriLanka  = time.FixedZone("Asia/Colombo", 5*3600+1800)

	// standardOrder is used until the first test. Measured on 16 Dec: Google 1.8 s, Azure 2.0 s, OpenAI 2.5 s from the end of the
	// caller's words to her first word.
	standardOrder = []string{"google-vertex/global", "azure", "openai"}

	customerPhone = regexp.MustCompile(`(?m)^Customer phone: .*$`)
)

// NewProviders reads the last choice from file. Run starts the tests.
func NewProviders(file, openRouterKey string, log *slog.Logger) *Providers {
	p := &Providers{log: log.With("component", "providers"), file: file, key: openRouterKey, base: openRouterBase, http: cascadeHTTP, now: time.Now,
		recent: map[string][]bool{}, aside: map[string]asideTime{}}
	raw, err := os.ReadFile(file)
	if err == nil {
		err = json.Unmarshal(raw, &p.state)
	}
	if err != nil && !os.IsNotExist(err) {
		p.log.Warn("providers: saved choice not readable, using the standard order", "err", err)
		p.state = providerState{}
	}
	if !sameProviders(p.state.Order, standardOrder) {
		p.state.Order = slices.Clone(standardOrder)
	}
	p.state.Samples = slices.DeleteFunc(p.state.Samples, func(s *sampleSet) bool { return s == nil })
	p.log.Info("providers: ready", "order", p.state.Order, "last_test", p.state.LastTest)
	return p
}

func sameProviders(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// order is the order for a new call.
func (p *Providers) order() []string {
	if p == nil {
		return standardOrder
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.state.Order)
}

// usable puts the providers that are set aside at the end of a call's order.
func (p *Providers) usable(order []string) []string {
	if len(order) == 0 {
		order = standardOrder
	}
	if p == nil {
		return order
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	var good, away []string
	for _, name := range order {
		if now.Before(p.aside[name].until) {
			away = append(away, name)
		} else {
			good = append(good, name)
		}
	}
	return append(good, away...)
}

// report says whether a reply of a real call started late at the provider that was asked first.
func (p *Providers) report(provider string, late bool) {
	if p == nil {
		return
	}
	if ev := p.count(provider, late); ev != nil {
		p.history(*ev)
	}
}

// count returns an event if the provider is set aside now.
func (p *Providers) count(provider string, late bool) *providerEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.state.Real == nil {
		p.state.Real = map[string]realReplies{}
	}
	real := p.state.Real[provider]
	real.Replies++
	if late {
		real.Late++
	}
	p.state.Real[provider], p.dirty = real, true
	if now.Before(p.aside[provider].until) {
		return nil // asked before it was set aside, or all of them are
	}
	r := append(p.recent[provider], late)
	r = r[max(0, len(r)-watchReplies):]
	p.recent[provider] = r
	n := 0
	for _, l := range r {
		if l {
			n++
		}
	}
	if n < watchLate {
		return nil
	}
	delete(p.recent, provider)
	until := now.Add(watchAside)
	p.aside[provider] = asideTime{now, until}
	why := fmt.Sprintf("%d of the last %d real replies started late", n, len(r))
	p.log.Warn("providers: slow in real calls, set aside", "provider", provider, "why", why, "until", until.In(sriLanka).Format("15:04"))
	return &providerEvent{Event: "set aside", Provider: provider, Until: until.In(sriLanka).Format("15:04"), Why: why}
}

// takeBack ends the time aside. usable looks at the clock itself; this is for the log and the history.
func (p *Providers) takeBack() {
	now := p.now()
	var back []string
	p.mu.Lock()
	for name, a := range p.aside {
		if !now.Before(a.until) {
			delete(p.aside, name)
			back = append(back, name)
		}
	}
	p.mu.Unlock()
	p.logBack(back, "its time aside is over")
}

func (p *Providers) logBack(names []string, why string) {
	slices.Sort(names)
	for _, name := range names {
		p.log.Info("providers: back in use", "provider", name, "why", why)
		p.history(providerEvent{Event: "back", Provider: name, Why: why})
	}
}

// history adds a line to the history file, which is next to the state file. It holds no words of calls.
func (p *Providers) history(ev providerEvent) {
	ev.At = p.now().In(sriLanka).Format("2006-01-02 15:04:05")
	raw, err := json.Marshal(ev)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(p.file), 0o700)
	}
	var f *os.File
	if err == nil {
		f, err = os.OpenFile(strings.TrimSuffix(p.file, ".json")+"-history.jsonl", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	}
	if err == nil {
		_, err = f.Write(append(raw, '\n'))
		err = errors.Join(err, f.Close())
	}
	if err != nil {
		p.log.Error("providers: could not write the history", "err", err)
	}
}

// remember keeps a moment of a real call for the next tests, without the caller's number.
func (p *Providers) remember(c llmConfig, messages []map[string]any) {
	if p == nil || c.model != testedModel || len(messages) < 3 || messages[0]["role"] != "system" || messages[len(messages)-1]["role"] != "user" {
		return
	}
	system, _ := messages[0]["content"].(string)
	rest := slices.Clone(messages[1:])
	for i, m := range rest {
		if s, ok := m["content"].(string); ok && customerPhone.MatchString(s) {
			m = maps.Clone(m)
			m["content"] = customerPhone.ReplaceAllString(s, "Customer phone: +94770000000")
			rest[i] = m
		}
	}
	moment, err := json.Marshal(rest)
	tools, err2 := json.Marshal(c.tools)
	if err != nil || err2 != nil {
		return
	}
	h := sha256.New()
	for _, s := range []string{c.model, c.effort, system, string(tools)} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	id := hex.EncodeToString(h.Sum(nil))[:16]

	p.mu.Lock()
	defer p.mu.Unlock()
	i := slices.IndexFunc(p.state.Samples, func(s *sampleSet) bool { return s.ID == id })
	if i < 0 {
		if len(p.state.Samples) >= sampleSets { // the one that wasn't used for the longest time goes
			old := slices.MinFunc(p.state.Samples, func(a, b *sampleSet) int { return a.Used.Compare(b.Used) })
			p.state.Samples = slices.DeleteFunc(p.state.Samples, func(s *sampleSet) bool { return s == old })
		}
		p.state.Samples = append(p.state.Samples, &sampleSet{ID: id, Model: c.model, Effort: c.effort, System: system, Tools: tools})
		i = len(p.state.Samples) - 1
	}
	s := p.state.Samples[i]
	s.Used, p.dirty = p.now(), true
	if slices.ContainsFunc(s.Moments, func(m json.RawMessage) bool { return string(m) == string(moment) }) {
		return
	}
	s.Moments = append(s.Moments, moment)
	s.Moments = slices.Clone(s.Moments[max(0, len(s.Moments)-sampleMoments):])
}

// testSet is the prompt to test with: one with enough moments, the most recent of those. Changing between prompts would measure
// how fast a provider reads a prompt it hasn't seen, which is rare in real calls.
func (p *Providers) testSet() (sampleSet, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var best *sampleSet
	for _, s := range p.state.Samples {
		if len(s.Moments) < testMinMoments {
			continue
		}
		if n, b := min(len(s.Moments), testRounds), 0; best != nil {
			if b = min(len(best.Moments), testRounds); n < b || n == b && !s.Used.After(best.Used) {
				continue
			}
		}
		best = s
	}
	if best == nil {
		return sampleSet{}, false
	}
	out := *best
	out.Moments = slices.Clone(best.Moments)
	return out, true
}

// lastTestTime is the latest test time that has come.
func lastTestTime(now time.Time) time.Time {
	now = now.In(sriLanka)
	at := func(days, hour int) time.Time {
		return time.Date(now.Year(), now.Month(), now.Day()+days, hour, 0, 0, 0, sriLanka)
	}
	for _, h := range slices.Backward(testHours) {
		if t := at(0, h); !t.After(now) {
			return t
		}
	}
	return at(-1, testHours[len(testHours)-1])
}

// Run does the tests until ctx ends. A test that was missed because the server was off is done after it starts.
func (p *Providers) Run(ctx context.Context) {
	if p == nil {
		return
	}
	select { // let the calls settle after a start
	case <-ctx.Done():
		return
	case <-time.After(30 * time.Second):
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	saved := time.Now()
	for {
		p.takeBack()
		p.testIfDue(ctx)
		if time.Since(saved) > time.Minute || ctx.Err() != nil {
			saved = time.Now()
			p.save(false)
		}
		select {
		case <-ctx.Done():
			p.save(false)
			return
		case <-tick.C:
		}
	}
}

func (p *Providers) testIfDue(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			p.log.Error("providers: panic recovered", "panic", r)
		}
	}()
	slot := lastTestTime(p.now())
	p.mu.Lock()
	due := p.state.LastTest.Before(slot)
	p.mu.Unlock()
	if !due {
		return
	}
	set, ok := p.testSet()
	if !ok {
		if !p.noted.Equal(slot) {
			p.noted = slot
			p.log.Info("providers: no moments of real calls to test with yet")
		}
		return
	}
	began := p.now()
	p.log.Info("providers: test started", "for", slot.Format("15:04"), "moments", len(set.Moments))
	results := p.measure(ctx, set)
	took := p.now().Sub(began)
	if ctx.Err() != nil {
		return // done again after the restart
	}
	for _, r := range results {
		p.log.Info("providers: result", "provider", r.Provider, "score_ms", r.Score, "median_ms", r.Median, "average_ms", r.Average, "answers", r.Answers, "errors", r.Errors, "cached_pct", r.CachedPct, "cost_usd", r.CostUSD, "times_ms", r.Times)
	}
	if wait := slot.Add(testChangeAfter).Sub(p.now()); wait > 0 {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
	p.apply(slot, began, took, set.ID, results)
}

func (p *Providers) apply(slot, began time.Time, took time.Duration, prompt string, results []providerResult) {
	p.mu.Lock()
	old := p.state.Order
	order, why := chooseOrder(old, results)
	real := p.state.Real
	p.state.Order, p.state.LastTest, p.state.Results, p.state.Real = order, slot, results, nil
	var back []string
	if why != "no usable result" {
		for name, a := range p.aside { // the test is newer than what the watch saw
			if a.since.Before(began) {
				delete(p.aside, name)
				back = append(back, name)
			}
		}
		clear(p.recent)
	}
	p.mu.Unlock()
	changed := old[0] != order[0]
	p.log.Info("providers: decided", "changed", changed, "first", order[0], "before", old[0], "order", order, "why", why, "real_calls", real)
	p.history(providerEvent{Event: "test", For: slot.Format("2006-01-02 15:04"), TookS: int(took.Seconds()), Prompt: prompt, Changed: &changed,
		Before: old, After: order, Why: why, Results: results, RealCalls: real})
	p.logBack(back, "a new test was done")
	p.save(true)
}

// chooseOrder puts the fastest provider first if it is clearly faster than the current one, and the others behind it by speed.
func chooseOrder(current []string, results []providerResult) ([]string, string) {
	by := map[string]providerResult{}
	for _, r := range results {
		if r.usable() {
			by[r.Provider] = r
		}
	}
	if len(by) == 0 {
		return slices.Clone(current), "no usable result"
	}
	order := slices.Clone(current)
	slices.SortStableFunc(order, func(a, b string) int {
		ra, oka := by[a]
		rb, okb := by[b]
		switch {
		case oka && okb:
			return ra.Score - rb.Score
		case oka:
			return -1
		case okb:
			return 1
		}
		return 0
	})
	now, ok := by[current[0]]
	switch {
	case order[0] == current[0]:
		return order, "still the fastest"
	case !ok:
		return order, "the current one failed"
	case now.Score-by[order[0]].Score >= testClearlyMs:
		return order, "clearly faster"
	}
	order = slices.DeleteFunc(order, func(s string) bool { return s == current[0] })
	return append([]string{current[0]}, order...), "about the same"
}

// measure asks all providers the same things at the same moments, one thing after another.
func (p *Providers) measure(ctx context.Context, set sampleSet) []providerResult {
	ctx, cancel := context.WithTimeout(ctx, testMaxTime)
	defer cancel()
	var tools []map[string]any
	_ = json.Unmarshal(set.Tools, &tools)
	names := standardOrder
	type total struct {
		usage llmUsage
		err   string
	}
	totals := make([]total, len(names))         // each provider only writes its own
	ask := func(moment json.RawMessage) []int { // first words in ms per provider; -1 is an error
		var rest []map[string]any
		_ = json.Unmarshal(moment, &rest)
		messages := append([]map[string]any{{"role": "system", "content": set.System}}, rest...)
		out := make([]int, len(names))
		var wg sync.WaitGroup
		for i, name := range names {
			wg.Add(1)
			go func() {
				defer wg.Done()
				actx, stop := context.WithTimeout(ctx, testAnswerMax)
				defer stop()
				c := llmConfig{apiKey: p.key, model: set.Model, effort: set.Effort, tools: tools, base: p.base, http: p.http, only: name}
				began, words := time.Now(), time.Duration(0)
				r := thinkOnce(actx, c, c.model, messages, func() bool { return true }, func(string) {
					if words == 0 {
						words = time.Since(began)
					}
				})
				if words == 0 {
					words = time.Since(began) // it only used a tool
				}
				u := &totals[i].usage
				u.prompt, u.cached, u.cost = u.prompt+r.usage.prompt, u.cached+r.usage.cached, u.cost+r.usage.cost
				if out[i] = int(words.Milliseconds()); r.err != nil {
					out[i] = -1
					if ctx.Err() == nil {
						totals[i].err = r.err.Error()
						p.log.Warn("providers: no answer in the test", "provider", name, "err", r.err)
					}
				}
			}()
		}
		wg.Wait()
		return out
	}

	moments := slices.Clone(set.Moments)
	rand.Shuffle(len(moments), func(i, j int) { moments[i], moments[j] = moments[j], moments[i] })
	ask(moments[0]) // not counted: now all of them remember the prompt, as in a real call
	times := make([][]int, len(names))
	rounds := 0
	for ; rounds < testRounds; rounds++ {
		got := ask(moments[rounds%len(moments)])
		if ctx.Err() != nil {
			break // this round was cut off
		}
		for i, ms := range got {
			times[i] = append(times[i], ms)
		}
	}
	if rounds < testMinRounds {
		p.log.Warn("providers: too few answers in time", "rounds", rounds)
		return nil
	}
	out := make([]providerResult, len(names))
	for i, name := range names {
		r, t := summarize(name, times[i]), totals[i]
		r.CostUSD, r.LastError = math.Round(t.usage.cost*1e4)/1e4, t.err
		if t.usage.prompt > 0 {
			r.CachedPct = 100 * t.usage.cached / t.usage.prompt
		}
		out[i] = r
	}
	return out
}

func summarize(name string, times []int) providerResult {
	r := providerResult{Provider: name, Times: times}
	ms := make([]int, 0, len(times))
	sum := 0
	for _, t := range times {
		if t < 0 {
			r.Errors++
			t = int(testAnswerMax.Milliseconds())
		} else {
			r.Answers++
		}
		ms = append(ms, t)
		sum += t
	}
	if len(ms) == 0 {
		return r
	}
	slices.Sort(ms)
	r.Median = (ms[(len(ms)-1)/2] + ms[len(ms)/2]) / 2
	r.Average = sum / len(ms)
	r.Score = (r.Median + r.Average) / 2
	return r
}

// save writes the state if it changed (or always). The file holds words of real calls: only the server may read it.
func (p *Providers) save(always bool) {
	p.mu.Lock()
	if !always && !p.dirty {
		p.mu.Unlock()
		return
	}
	p.dirty = false
	raw, err := json.Marshal(p.state)
	p.mu.Unlock()
	if err == nil {
		err = os.MkdirAll(filepath.Dir(p.file), 0o700)
	}
	tmp := p.file + ".tmp"
	if err == nil {
		err = os.WriteFile(tmp, raw, 0o600)
	}
	if err == nil {
		err = os.Rename(tmp, p.file)
	}
	if err != nil {
		p.log.Error("providers: could not save", "err", strings.TrimSpace(err.Error()))
	}
}
