package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const google, azure, openai = "google-vertex/global", "azure", "openai"

func newTestProviders(t *testing.T) *Providers {
	t.Helper()
	return NewProviders(filepath.Join(t.TempDir(), "data", "providers.json"), "key", slog.New(slog.NewTextHandler(io.Discard, nil)))
}

func terraConfig(p *Providers) llmConfig {
	return llmConfig{model: testedModel, effort: "none", providers: p, order: p.order(), watched: true}
}

func moments(p *Providers, system string, n int) {
	for i := range n {
		p.remember(terraConfig(p), []map[string]any{{"role": "system", "content": system},
			{"role": "user", "content": "[LIVE CALL CONTEXT]\nDirection: inbound\nCustomer phone: +94711111111\n[END]"}, {"role": "user", "content": fmt.Sprint("line ", i)}})
	}
}

func historyFile(p *Providers) string {
	return filepath.Join(filepath.Dir(p.file), "providers-history.jsonl")
}

func readHistory(t *testing.T, p *Providers) (out []providerEvent) {
	t.Helper()
	raw, err := os.ReadFile(historyFile(p))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e providerEvent
		if err := json.Unmarshal([]byte(l), &e); err != nil {
			t.Fatal(err, l)
		}
		out = append(out, e)
	}
	return out
}

func TestLastTestTime(t *testing.T) {
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04:05", s, sriLanka)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for now, want := range map[string]string{
		"2027-01-02 07:59:59": "2027-01-01 22:00:00",
		"2027-01-02 08:00:00": "2027-01-02 08:00:00",
		"2027-01-02 13:59:59": "2027-01-02 08:00:00",
		"2027-01-02 14:00:00": "2027-01-02 14:00:00",
		"2027-01-02 19:30:00": "2027-01-02 19:00:00",
		"2027-01-02 22:00:01": "2027-01-02 22:00:00",
		"2027-01-01 00:10:00": "2026-12-31 22:00:00",
	} {
		if got := lastTestTime(at(now).UTC()); !got.Equal(at(want)) { // the server's clock is UTC
			t.Errorf("at %s: %v, want %s", now, got, want)
		}
	}
}

func TestChooseOrder(t *testing.T) {
	r := func(name string, ms int) providerResult {
		return providerResult{Provider: name, Score: ms, Answers: 20}
	}
	bad := func(name string) providerResult {
		return providerResult{Provider: name, Score: 900, Answers: 15, Errors: 5}
	}
	for _, c := range []struct {
		name    string
		current []string
		results []providerResult
		want    []string
	}{
		{"clearly faster", []string{google, azure, openai}, []providerResult{r(google, 1386), r(azure, 1313), r(openai, 1241)}, []string{openai, azure, google}},
		{"exactly 100 ms", []string{google, azure, openai}, []providerResult{r(google, 1300), r(azure, 1200), r(openai, 1400)}, []string{azure, google, openai}},
		{"about the same", []string{google, azure, openai}, []providerResult{r(google, 1299), r(azure, 1250), r(openai, 1200)}, []string{google, openai, azure}},
		{"still the fastest", []string{openai, google, azure}, []providerResult{r(google, 1300), r(azure, 1200), r(openai, 1100)}, []string{openai, azure, google}},
		{"current failed", []string{google, azure, openai}, []providerResult{bad(google), r(azure, 1500), r(openai, 1450)}, []string{openai, azure, google}},
		{"another failed", []string{google, azure, openai}, []providerResult{r(google, 1300), r(azure, 1290), bad(openai)}, []string{google, azure, openai}},
		{"all failed", []string{openai, azure, google}, []providerResult{bad(google), bad(azure), bad(openai)}, []string{openai, azure, google}},
		{"no result", []string{openai, azure, google}, nil, []string{openai, azure, google}},
	} {
		before := slices.Clone(c.current)
		if got, why := chooseOrder(c.current, c.results); !slices.Equal(got, c.want) || !slices.Equal(before, c.current) {
			t.Errorf("%s: %v (%s), want %v", c.name, got, why, c.want)
		}
	}
}

func TestSummarize(t *testing.T) {
	if r := summarize(azure, []int{1000, 1200, 1100, 3100}); r.Median != 1150 || r.Average != 1600 || r.Score != 1375 || r.Answers != 4 || !r.usable() {
		t.Fatalf("%+v", r)
	}
	if r := summarize(azure, []int{1000, -1, 1000}); r.Errors != 1 || r.Average != 2666 || r.usable() {
		t.Fatalf("%+v", r)
	}
	if summarize(azure, nil).usable() {
		t.Fatal("no answers are no result")
	}
}

func TestSlowProviderIsSetAside(t *testing.T) {
	p := newTestProviders(t)
	now := time.Now()
	p.now = func() time.Time { return now }
	first := func(want string) {
		t.Helper()
		if got := p.usable([]string{google, azure, openai}); got[0] != want || !sameProviders(got, standardOrder) {
			t.Fatalf("order %v, want %s first", got, want)
		}
	}
	for _, late := range []bool{true, false, true, false, false, true} { // never 3 of 5
		p.report(google, late)
		first(google)
	}
	p.report(google, true)
	first(azure) // in calls that are going on, too
	for range 3 {
		p.report(google, true) // replies that were already asked
		p.report(azure, true)
	}
	first(openai)
	for range 3 {
		p.report(openai, true)
	}
	first(google) // all are slow: nothing better to do
	p.takeBack()
	now = now.Add(watchAside)
	first(google)
	p.takeBack()
	p.takeBack()
	var got []string
	for _, e := range readHistory(t, p) {
		got = append(got, e.Event+" "+e.Provider)
	}
	if want := []string{"set aside " + google, "set aside " + azure, "set aside " + openai, "back " + azure, "back " + google, "back " + openai}; !slices.Equal(got, want) {
		t.Fatalf("history %v", got)
	}
	p.report(google, true)
	first(google) // it starts from zero
	if !slices.Equal(p.order(), standardOrder) {
		t.Fatal("the watch must not change the tested order")
	}
}

func TestRemember(t *testing.T) {
	p := newTestProviders(t)
	moments(p, "A", 3)
	moments(p, "A", 3) // the same again
	if n := len(p.state.Samples); n != 1 || len(p.state.Samples[0].Moments) != 3 {
		t.Fatalf("%d sets", n)
	}
	if raw, _ := json.Marshal(p.state); strings.Contains(string(raw), "711111111") || !strings.Contains(string(raw), "+94770000000") {
		t.Fatal("the caller's number is kept")
	}
	if _, ok := p.testSet(); ok {
		t.Fatal("too few moments")
	}
	moments(p, "A", sampleMoments+10)
	if n := len(p.state.Samples[0].Moments); n != sampleMoments {
		t.Fatalf("%d moments", n)
	}
	base := time.Now()
	for i, s := range []string{"B", "C", "D", "E"} {
		p.now = func() time.Time { return base.Add(time.Duration(i+1) * time.Hour) }
		moments(p, s, 6)
	}
	if len(p.state.Samples) != sampleSets || slices.ContainsFunc(p.state.Samples, func(s *sampleSet) bool { return s.System == "A" }) {
		t.Fatal("the oldest prompt should go")
	}
	moments(p, "C", 25)
	if s, ok := p.testSet(); !ok || s.System != "C" {
		t.Fatalf("test with %q", s.System)
	}
	n := len(p.state.Samples)
	luna := terraConfig(p)
	luna.model = "openai/gpt-6-luna"
	p.remember(luna, []map[string]any{{"role": "system", "content": "X"}, {"role": "user", "content": "a"}, {"role": "user", "content": "b"}})
	p.remember(terraConfig(p), []map[string]any{{"role": "system", "content": "X"}, {"role": "user", "content": "a"}, {"role": "system", "content": "cue"}})
	if len(p.state.Samples) != n {
		t.Fatal("only what callers said to GPT Terra is a moment")
	}
}

// providerServer answers each provider after its own time.
func providerServer(t *testing.T, p *Providers, delay map[string]time.Duration, fail string) func() map[string]int {
	var mu sync.Mutex
	asked := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string
			Messages []map[string]any
			Provider map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		only, _ := body.Provider["only"].([]any)
		if len(only) != 1 || body.Provider["allow_fallbacks"] != false || body.Provider["data_collection"] != "deny" || body.Model != testedModel ||
			body.Messages[0]["role"] != "system" || len(body.Messages) != 3 {
			t.Errorf("request %+v", body)
			return
		}
		name := only[0].(string)
		mu.Lock()
		asked[name]++
		mu.Unlock()
		if name == fail {
			http.Error(w, "busy", 503)
			return
		}
		time.Sleep(delay[name])
		say(w, hello+"\n\ndata: "+`{"usage":{"prompt_tokens":1000,"completion_tokens":5,"cost":0.0001,"prompt_tokens_details":{"cached_tokens":900}}}`)
	}))
	t.Cleanup(srv.Close)
	p.base, p.http = srv.URL, srv.Client()
	return func() map[string]int { mu.Lock(); defer mu.Unlock(); return asked }
}

func TestProviderTestChangesTheOrder(t *testing.T) {
	p := newTestProviders(t)
	moments(p, "A", 7)
	asked := providerServer(t, p, map[string]time.Duration{google: 160 * time.Millisecond, azure: 90 * time.Millisecond, openai: 5 * time.Millisecond}, "")
	slot := time.Date(2027, 1, 2, 14, 0, 0, 0, sriLanka)
	skew := slot.Add(testChangeAfter - 4*time.Second).Sub(time.Now()) // the change is due 4 s from now; the test takes about 3.5 s
	p.now = func() time.Time { return time.Now().Add(skew) }
	for range 3 {
		p.report(google, true)
	}
	old := p.order() // a call that is going on
	done := make(chan time.Time)
	go func() { p.testIfDue(context.Background()); done <- p.now() }()
	time.Sleep(3 * time.Second)
	if got := p.order(); !slices.Equal(got, standardOrder) {
		t.Errorf("changed before its time: %v", got)
	}
	if at := <-done; at.Before(slot.Add(testChangeAfter)) || at.After(slot.Add(testChangeAfter+2*time.Second)) {
		t.Errorf("changed at %v", at)
	}
	if got := p.order(); !slices.Equal(got, []string{openai, azure, google}) {
		t.Fatalf("order %v", got)
	}
	if got := p.usable(old); got[0] != google {
		t.Fatalf("a call that was going on should keep its order, and google isn't set aside any more: %v", got)
	}
	for name, n := range asked() {
		if n != testRounds+1 {
			t.Errorf("%s was asked %d times", name, n)
		}
	}
	p.testIfDue(context.Background()) // not due again
	if asked()[google] != testRounds+1 {
		t.Fatal("tested twice")
	}
	q := NewProviders(p.file, "key", p.log) // after a restart
	if !slices.Equal(q.order(), p.order()) || !q.state.LastTest.Equal(slot) || len(q.state.Samples[0].Moments) != 7 {
		t.Fatalf("not kept: %+v", q.state.Order)
	}
	h := readHistory(t, p)
	if len(h) != 3 || h[0].Event != "set aside" || h[0].Provider != google || h[0].Why != "3 of the last 3 real replies started late" {
		t.Fatalf("history %+v", h)
	}
	if e := h[1]; e.Event != "test" || e.For != "2027-01-02 14:00" || !strings.HasPrefix(e.At, "2027-01-02 14:02:0") || e.TookS < 1 || e.Prompt == "" || !*e.Changed ||
		e.Before[0] != google || e.After[0] != openai || e.Why != "clearly faster" || len(e.Results) != 3 || e.RealCalls[google] != (realReplies{3, 3}) {
		t.Fatalf("history of the test %+v", e)
	}
	for _, r := range h[1].Results {
		if len(r.Times) != testRounds || r.CachedPct != 90 || r.CostUSD != 0.0021 {
			t.Errorf("result %+v", r)
		}
	}
	if h[2].Event != "back" || h[2].Provider != google || len(p.state.Real) != 0 {
		t.Fatalf("history %+v", h[2])
	}
	if raw, _ := os.ReadFile(historyFile(p)); strings.Contains(string(raw), "line ") || strings.Contains(string(raw), "9477") {
		t.Fatal("words of a call in the history")
	}
	if st, err := os.Stat(p.file); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", st, err)
	}
}

func TestProviderTestWithFailures(t *testing.T) {
	p := newTestProviders(t)
	moments(p, "A", 20)
	providerServer(t, p, nil, google)
	p.testIfDue(context.Background())
	if got := p.order(); got[0] == google || got[2] != google {
		t.Fatalf("order %v", got)
	}
	if h := readHistory(t, p); len(h) != 1 || h[0].Why != "the current one failed" || h[0].Results[0].Errors != testRounds || !strings.Contains(h[0].Results[0].LastError, "503") || h[0].Results[0].Times[0] != -1 {
		t.Fatalf("history %+v", h)
	}
	before := p.order()
	p.state.LastTest = time.Time{}
	p.base = "http://127.0.0.1:1" // nothing answers
	p.testIfDue(context.Background())
	if got := p.order(); !slices.Equal(got, before) || p.state.LastTest.IsZero() {
		t.Fatalf("order %v, last test %v", got, p.state.LastTest)
	}
	p.state.LastTest = time.Time{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the server stops in the middle
	p.testIfDue(ctx)
	if !p.state.LastTest.IsZero() {
		t.Fatal("a broken-off test must be done again")
	}
}

func TestProvidersFileDamaged(t *testing.T) {
	file := filepath.Join(t.TempDir(), "p.json")
	for _, s := range []string{"{", `{"order":["azure"]}`, `{"order":["azure","azure","openai"],"samples":[null]}`} {
		if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		p := NewProviders(file, "key", slog.New(slog.NewTextHandler(io.Discard, nil)))
		if !slices.Equal(p.order(), standardOrder) || len(p.state.Samples) != 0 {
			t.Fatalf("%s: %v", s, p.order())
		}
	}
}

// Real replies: the watched provider is the one that was asked first, and the second request goes to the next one.
func TestRepliesAreWatched(t *testing.T) {
	p := newTestProviders(t)
	p.state.Order = []string{openai, google, azure}
	late := func(n int, w http.ResponseWriter, r *http.Request) {
		if n == 0 {
			<-r.Context().Done()
			return
		}
		say(w, hello)
	}
	got, r := firstAsked(t, terraConfig(p), late)
	if !slices.Equal(got, []string{openai, google}) || r.asked != openai || !slices.Equal(p.recent[openai], []bool{true}) || len(p.recent) != 1 {
		t.Fatalf("asked %v, recent %v", got, p.recent)
	}
	quick := func(_ int, w http.ResponseWriter, _ *http.Request) { say(w, hello) }
	firstAsked(t, terraConfig(p), quick)
	c := terraConfig(p)
	c.watched = false // the first request of a call
	firstAsked(t, c, late)
	firstAsked(t, terraConfig(p), func(n int, w http.ResponseWriter, _ *http.Request) {
		if n == 0 {
			http.Error(w, "busy", 503)
			return
		}
		say(w, hello)
	})
	if !slices.Equal(p.recent[openai], []bool{true, false, true}) {
		t.Fatalf("recent %v", p.recent)
	}
	call := terraConfig(p)
	firstAsked(t, call, late)
	if got, _ := firstAsked(t, call, quick); !slices.Equal(got, []string{google}) {
		t.Fatalf("after three late replies the same call still asked %v", got)
	}
}

func TestCallUsesTheFastestProvider(t *testing.T) {
	p := newTestProviders(t)
	p.state.Order = []string{openai, azure, google}
	f := newFakeChain(t)
	f.brain = func(int, map[string]any) fakeAnswer { return fakeAnswer{words: []string{"හරි."}} }
	c := newTestCall(t, f, func(o *CascadeOptions) { o.Providers, o.Config.LLM = p, testedModel })
	p.mu.Lock()
	p.state.Order = []string{azure, openai, google} // a test ends during the call
	p.mu.Unlock()
	c.answer()
	for i := range 2 {
		c.talk(400)
		c.quiet(700)
		eventually(t, "answer", func() bool { n, _, _ := f.count(); return n > i })
		c.quiet(1500)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, q := range f.requests {
		if o := q["provider"].(map[string]any)["order"].([]any); o[0] != openai {
			t.Fatalf("asked %v", o)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.state.Samples) != 1 || len(p.recent[openai]) == 0 || slices.Contains(p.recent[openai], true) {
		t.Fatalf("samples %d, recent %v", len(p.state.Samples), p.recent)
	}
}
