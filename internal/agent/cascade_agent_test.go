package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wacalls/internal/voip/media"

	"github.com/coder/websocket"
)

// fakeChain plays Google (live and clip transcription), OpenRouter and ElevenLabs for one agent.
type fakeChain struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	live     func(turn int, audio int) (text string, drop bool) // turn counts finished turns; audio is in samples
	clip     func(try int) (status int, text string)
	brain    func(n int, req map[string]any) fakeAnswer
	ttsDrop  func(conn int) bool // close the connection at its first line
	turns    []int
	clips    int
	requests []map[string]any
	spoken   []string
	ttsConns int
	ttsURL   string
	first    map[string]any
	setups   []map[string]any
	keyOK    atomic.Bool
}

type fakeAnswer struct {
	words  []string
	tools  []llmCall
	status int
	delay  time.Duration
}

const fakeSamplesPerRune = 1143 // 14 characters a second

func newFakeChain(t *testing.T) *fakeChain {
	f := &fakeChain{t: t}
	f.live = func(int, int) (string, bool) { return "හලෝ", false }
	f.clip = func(int) (int, string) { return 200, "" }
	f.brain = func(int, map[string]any) fakeAnswer {
		return fakeAnswer{words: []string{"හරි ", "සර්, ", "මම ", "කියන්නම්."}}
	}
	ctx := context.Background()
	write := func(c *websocket.Conn, v any) { b, _ := json.Marshal(v); _ = c.Write(ctx, websocket.MessageText, b) }
	read := func(c *websocket.Conn) (map[string]any, bool) {
		_, b, err := c.Read(ctx)
		if err != nil {
			return nil, false
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws/", func(w http.ResponseWriter, r *http.Request) { // gemini-transcribe-live-1
		f.keyOK.Store(r.Header.Get("X-Goog-Api-Key") == "g" && r.URL.RawQuery == "")
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		m, ok := read(c)
		if !ok {
			return
		}
		f.mu.Lock()
		f.setups = append(f.setups, m)
		f.mu.Unlock()
		write(c, map[string]any{"setupComplete": map[string]any{}})
		n := 0
		for {
			m, ok := read(c)
			if !ok {
				return
			}
			in, _ := m["realtimeInput"].(map[string]any)
			if a, ok := in["audio"].(map[string]any); ok {
				b, _ := base64.StdEncoding.DecodeString(a["data"].(string))
				n += len(b) / 2
			}
			if _, ok := in["activityEnd"]; ok {
				f.mu.Lock()
				turn := len(f.turns)
				f.turns = append(f.turns, n)
				live := f.live
				f.mu.Unlock()
				text, drop := live(turn, n)
				if drop {
					_ = c.Close(websocket.StatusInternalError, "high demand")
					return
				}
				if text != "" {
					write(c, map[string]any{"serverContent": map[string]any{"inputTranscription": map[string]any{"text": text}}})
				}
			}
		}
	})
	mux.HandleFunc("/v1beta/models/", func(w http.ResponseWriter, r *http.Request) { // gemini-transcribe-1
		f.mu.Lock()
		try, clip := f.clips, f.clip
		f.clips++
		f.mu.Unlock()
		status, text := clip(try)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": text}}}}}})
	})
	mux.HandleFunc("/api/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.mu.Lock()
		n, brain := len(f.requests), f.brain
		f.requests = append(f.requests, req)
		f.mu.Unlock()
		a := brain(n, req)
		time.Sleep(a.delay)
		if a.status != 0 {
			http.Error(w, "busy", a.status)
			return
		}
		ev := func(v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, ": ping\n\ndata: %s\n\n", b)
			w.(http.Flusher).Flush()
		}
		for _, s := range a.words {
			ev(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": s}}}})
		}
		for i, c := range a.tools { // the arguments arrive in two pieces
			h := strings.IndexByte(c.Args, ' ') + 1
			ev(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": c.ID, "function": map[string]any{"name": c.Name, "arguments": c.Args[:h]}}}}}}})
			ev(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": c.Args[h:]}}}}}}})
		}
		ev(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 1000, "completion_tokens": 20, "cost": 0.0002, "prompt_tokens_details": map[string]any{"cached_tokens": 980}}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
	mux.HandleFunc("/v1/text-to-dialogue/stream-input", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		first, ok := read(c)
		if !ok {
			return
		}
		f.mu.Lock()
		conn := f.ttsConns
		f.ttsConns++
		f.ttsURL, f.first = r.URL.RawQuery, first
		f.mu.Unlock()
		for {
			m, ok := read(c)
			if !ok {
				return
			}
			if in, ok := m["inputs"].([]any); ok {
				text := in[0].(map[string]any)["text"].(string)
				f.mu.Lock()
				drop := f.ttsDrop != nil && f.ttsDrop(conn)
				if !drop {
					f.spoken = append(f.spoken, text)
				}
				f.mu.Unlock()
				if drop {
					write(c, map[string]any{"error": "quota_exceeded", "message": "no", "code": 1008})
					return
				}
				pcm := make([]float32, runeCount(text)*fakeSamplesPerRune)
				for i := range pcm {
					pcm[i] = 0.1
				}
				write(c, map[string]any{"audio": base64.StdEncoding.EncodeToString(media.PCMFloat32ToInt16LE(pcm))})
			}
			if m["flush"] == true {
				write(c, map[string]any{"is_final_audio_for_turn": true})
			}
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeChain) request(i int) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.requests) {
		f.t.Fatalf("request %d was never sent", i)
	}
	var out []map[string]any
	for _, m := range f.requests[i]["messages"].([]any) {
		out = append(out, m.(map[string]any))
	}
	return out
}

func (f *fakeChain) count() (requests, turns, clips int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests), len(f.turns), f.clips
}

func (f *fakeChain) said() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.spoken, "")
}

type recorder struct {
	mu          sync.Mutex
	samples     int
	interrupts  int
	transcripts []TranscriptMessage
}

func (r *recorder) feed(p []float32) { r.mu.Lock(); r.samples += len(p); r.mu.Unlock() }
func (r *recorder) intr()            { r.mu.Lock(); r.interrupts++; r.mu.Unlock() }
func (r *recorder) tr(m TranscriptMessage) {
	r.mu.Lock()
	r.transcripts = append(r.transcripts, m)
	r.mu.Unlock()
}
func (r *recorder) get() (int, int, []TranscriptMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.samples, r.interrupts, append([]TranscriptMessage(nil), r.transcripts...)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

// testCall is an agent on the fake servers, with a caller who talks in real time.
type testCall struct {
	*testing.T
	f     *fakeChain
	a     *CascadeAgent
	rec   *recorder
	tools chan FunctionCall
}

var greetingNo atomic.Int32

func newTestCall(t *testing.T, f *fakeChain, change func(*CascadeOptions)) *testCall {
	o := CascadeOptions{
		Config:        CascadeConfig{VoiceID: "hasini", Dictionary: "d1:v1", Fallback: "Zephyr", TurnTimeoutS: 60},
		ElevenLabsKey: "e", OpenRouterKey: "o", STTKey: "g", Prompt: "BUSINESS PROMPT", CallContext: "[LIVE CALL CONTEXT]\nx",
		Greeting: fmt.Sprintf("ආයුබෝවන් %d", greetingNo.Add(1)), // a new one each time, so it is never cached
		Tools:    []ToolDeclaration{{Name: "capture_lead", Parameters: json.RawMessage(`{"type":"object"}`)}},

		ElevenLabsBase: f.srv.URL, OpenRouterBase: f.srv.URL, GeminiHTTPBase: f.srv.URL, GeminiWSBase: "ws" + strings.TrimPrefix(f.srv.URL, "http"),
	}
	if change != nil {
		change(&o)
	}
	c := &testCall{T: t, f: f, rec: &recorder{}, tools: make(chan FunctionCall, 20)}
	c.a = NewCascadeAgent(o, nil)
	c.a.SetAudioCallbacks(c.rec.feed, c.rec.intr, c.rec.tr)
	c.a.OnToolCall = func(_ context.Context, fc FunctionCall) (map[string]any, error) {
		c.tools <- fc
		return map[string]any{"ok": true}, nil
	}
	t.Cleanup(c.a.Close)
	return c
}

// answer starts the call and lets the greeting finish.
func (c *testCall) answer() {
	c.Helper()
	if err := c.a.Start(); err != nil {
		c.Fatal(err)
	}
	c.a.TriggerGreeting()
	eventually(c.T, "greeting", func() bool { n, _, _ := c.rec.get(); return n > 0 })
	eventually(c.T, "greeting to finish", func() bool { return !c.a.IsModelSpeaking() })
}

func (c *testCall) talk(ms int)  { c.audio(ms, 0.1) }
func (c *testCall) quiet(ms int) { c.audio(ms, 0) }

// voice is a sound with the pitch of a human voice (160 Hz); talk is a loud sound without one.
func (c *testCall) voice(ms int) {
	pcm := make([]float32, frameSamples)
	start := time.Now()
	for k := 0; k < ms/frameMs; k++ {
		for i := range pcm {
			pcm[i] = 0.3 * float32((k*frameSamples+i)%100-50) / 50
		}
		c.a.FeedCallerAudio(append([]float32(nil), pcm...))
		time.Sleep(time.Until(start.Add(time.Duration(k+1) * frameMs * time.Millisecond)))
	}
}

func (c *testCall) audio(ms int, level float32) {
	pcm := make([]float32, frameSamples)
	for i := range pcm {
		pcm[i] = level * float32(1-2*(i%2))
	}
	start := time.Now()
	for k := 0; k < ms/frameMs; k++ {
		c.a.FeedCallerAudio(pcm)
		time.Sleep(time.Until(start.Add(time.Duration(k+1) * frameMs * time.Millisecond)))
	}
}

// tool waits for the agent's next tool call.
func (c *testCall) tool() FunctionCall {
	c.Helper()
	select {
	case fc := <-c.tools:
		return fc
	case <-time.After(5 * time.Second):
		c.Fatal("no tool call")
		return FunctionCall{}
	}
}

func (c *testCall) lines() []string {
	_, _, tr := c.rec.get()
	var out []string
	for _, m := range tr {
		out = append(out, m.Role+": "+m.Text)
	}
	return out
}

func roles(ms []map[string]any) string {
	var r []string
	for _, m := range ms {
		r = append(r, m["role"].(string))
	}
	return strings.Join(r, ",")
}

func TestCascadeNormalTurn(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) { return "ගාණ කීයද?", false }
	c := newTestCall(t, f, nil)
	if err := c.a.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if n, _, _ := c.rec.get(); n != 0 {
		t.Fatalf("greeting played before the call was answered: %d samples", n)
	}
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(500)
	c.quiet(440)
	if n, _, _ := c.rec.get(); n != before {
		t.Fatal("the agent spoke before the caller had been quiet for 600 ms")
	}
	if r, _, _ := f.count(); r != 1 {
		t.Fatalf("the answer should be in the making after a short pause, requests = %d", r)
	}
	c.quiet(400)
	eventually(t, "reply", func() bool { n, _, _ := c.rec.get(); return n > before })
	eventually(t, "reply to finish", func() bool { return !c.a.IsModelSpeaking() })
	eventually(t, "call log", func() bool { return len(c.lines()) == 3 })
	if got := c.lines(); got[1] != "user: ගාණ කීයද?" || got[2] != "assistant: හරි සර්, මම කියන්නම්." {
		t.Fatalf("call log = %v", got)
	}
	ms := f.request(0)
	if roles(ms) != "system,user,assistant,user" || ms[0]["content"] != "BUSINESS PROMPT" || !strings.HasPrefix(ms[1]["content"].(string), "[LIVE CALL CONTEXT]") ||
		!strings.HasPrefix(ms[2]["content"].(string), "ආයුබෝවන්") || ms[3]["content"] != "ගාණ කීයද?" {
		t.Fatalf("messages = %v", ms)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	req := f.requests[0]
	prov := req["provider"].(map[string]any)
	if req["model"] != "openai/gpt-6-luna" || prov["data_collection"] != "deny" || prov["sort"] != "latency" || prov["order"] != nil || req["reasoning"].(map[string]any)["effort"] != "none" || len(req["tools"].([]any)) != 1 {
		t.Fatalf("request = %v", req)
	}
	set := f.setups[0]["setup"].(map[string]any)
	if fmt.Sprint(set["inputAudioTranscription"].(map[string]any)["languageCodes"]) != "[si-LK ta-IN]" || !f.keyOK.Load() {
		t.Fatalf("transcription setup = %v (key in header only: %v)", set, f.keyOK.Load())
	}
	if !strings.Contains(f.ttsURL, "model_id=eleven_v4_turbo") || !strings.Contains(f.ttsURL, "language_code=si") ||
		f.first["pronunciation_dictionary_locators"] == nil || fmt.Sprint(f.first["voices"]) != "[hasini]" {
		t.Fatalf("voice setup = %s %v", f.ttsURL, f.first)
	}
	// 400 ms from before the first sound are sent too
	if f.turns[0] < 900*16 || f.turns[0] > 1300*16 {
		t.Fatalf("turn audio = %d ms", f.turns[0]/16)
	}
	st := c.a.VoiceStats()
	if st["caller_turns"] != 1 || st["provider"] != "gemini-stt+luna+elevenlabs-tts" || st["llm_cached_pct"] != 98.0 || st["reply_ms_p50"].(int) < 600 {
		t.Fatalf("stats = %v", st)
	}
}

// The caller pauses for 400 ms inside a sentence: the early answer is thrown away and the whole sentence is heard again.
func TestCascadeCallerGoesOn(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(turn, audio int) (string, bool) {
		if turn == 0 {
			return "මට", false
		}
		return "මට ගාණ කියන්න", false
	}
	c := newTestCall(t, f, nil)
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(420)
	c.talk(400)
	c.quiet(800)
	eventually(t, "reply", func() bool { n, _, _ := c.rec.get(); return n > before })
	if _, turns, _ := f.count(); turns != 2 || f.turns[1] < f.turns[0]+700*16 {
		t.Fatalf("turns = %v", f.turns)
	}
	if got := c.lines(); len(got) != 2 || got[1] != "user: මට ගාණ කියන්න" {
		t.Fatalf("call log = %v", got)
	}
	if ms := f.request(1); roles(ms) != "system,user,assistant,user" || ms[3]["content"] != "මට ගාණ කියන්න" {
		t.Fatalf("messages = %v", ms)
	}
	if c.a.VoiceStats()["early_answers_dropped"] != 1 {
		t.Fatal("dropped answer not counted")
	}
}

func TestCascadeTranscriberBusy(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) { return "", true }
	f.clip = func(try int) (int, string) {
		if try < 2 {
			return 503, ""
		}
		return 200, "හෙට එන්නම්"
	}
	c := newTestCall(t, f, nil)
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(700)
	eventually(t, "reply after the backup", func() bool { n, _, _ := c.rec.get(); return n > before })
	if _, _, clips := f.count(); clips != 3 || c.lines()[1] != "user: හෙට එන්නම්" || c.a.VoiceStats()["stt_backup_used"] != 1 {
		t.Fatalf("clips = %d, log = %v", clips, c.lines())
	}
}

// The backup has had too many requests: it isn't asked again, and the live model hears the same audio once more.
func TestCascadeBackupLimitReached(t *testing.T) {
	for name, x := range map[string]struct {
		drop   bool
		second string
	}{"nothing heard": {false, "හෙට එන්නම්"}, "connection lost": {true, "හෙට එන්නම්"}, "nothing again": {false, ""}} {
		t.Run(name, func(t *testing.T) {
			f := newFakeChain(t)
			f.live = func(turn, _ int) (string, bool) {
				if turn == 0 {
					return "", x.drop
				}
				return x.second, false
			}
			f.clip = func(int) (int, string) { return 429, "" }
			c := newTestCall(t, f, nil)
			c.answer()
			before, _, _ := c.rec.get()
			c.talk(400)
			c.quiet(700)
			eventually(t, "her answer", func() bool { n, _, _ := c.rec.get(); return n > before })
			_, turns, clips := f.count()
			f.mu.Lock()
			same := len(f.turns) == 2 && f.turns[0] == f.turns[1]
			f.mu.Unlock()
			if turns != 2 || clips != 1 || !same {
				t.Errorf("live %d times, backup %d times, same audio: %v", turns, clips, same)
			}
			ms := f.request(0)
			if last := ms[len(ms)-1]; x.second != "" && last["content"] != x.second {
				t.Errorf("she answers %v", last)
			} else if x.second == "" && !strings.Contains(last["content"].(string), "say it again") {
				t.Errorf("she must ask to repeat: %v", last)
			}
		})
	}
}

// Nothing can transcribe the turn: the agent asks the caller to repeat, and after three such turns Gemini takes over.
func TestCascadeTranscriberDown(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) { return "", true }
	f.clip = func(int) (int, string) { return 400, "" }
	c := newTestCall(t, f, nil)
	fb := &fakeVoice{}
	c.a.Fallback = func(bool, string) VoiceAgent { return fb }
	c.answer()
	for i := 0; i < 2; i++ {
		c.talk(300)
		c.quiet(700)
		eventually(t, "question to repeat", func() bool { r, _, _ := f.count(); return r == i+1 })
		eventually(t, "quiet again", func() bool { n, _, _ := c.rec.get(); return n > 0 && !c.a.IsModelSpeaking() })
	}
	ms := f.request(0)
	if last := ms[len(ms)-1]; last["role"] != "system" || !strings.Contains(last["content"].(string), "say it again") {
		t.Fatalf("messages = %v", ms)
	}
	c.talk(300)
	c.quiet(700)
	eventually(t, "fallback", func() bool { return fb.started.Load() && fb.triggered.Load() })
	if c.a.VoiceStats()["fallback_reason"] != "transcription_failed" {
		t.Fatalf("stats = %v", c.a.VoiceStats())
	}
}

func TestCascadeNoiseIgnored(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) { return "", false }
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(300)
	c.quiet(1200)
	if r, _, clips := f.count(); r != 0 || clips != 1 {
		t.Fatalf("requests = %d, clips = %d", r, clips)
	}
	if st := c.a.VoiceStats(); st["noise_ignored"] != 1 || st["caller_turns"] != 0 {
		t.Fatalf("stats = %v", st)
	}
}

const longAnswer = "අපේ පැකේජ් එක ඇතුළේ හැම දේම තියෙනවා සර්, කෝල් වලට උත්තර දෙනවා, මැසේජ් වලට උත්තර දෙනවා, ඕඩර් ගන්නවා, ඒ වගේම ඔයාට රිපෝට් එකකුත් එවනවා."

func wordsOf(s string) []string { return strings.SplitAfter(s, " ") }

// Barge-in with words: the agent stops, history keeps only what was heard, and the new question is answered.
func TestCascadeBargeIn(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(turn, _ int) (string, bool) {
		return []string{"මොනවද තියෙන්නේ?", "ඕඩර් ගැන කියන්න"}[min(turn, 1)], false
	}
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{words: wordsOf(longAnswer)}
		}
		return fakeAnswer{words: []string{"හරි සර්."}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(700)
	eventually(t, "long reply", func() bool { n, _, _ := c.rec.get(); return n > before+5*16000 })
	c.quiet(2000)
	c.talk(200) // too short to stop the agent
	c.quiet(400)
	if _, i, _ := c.rec.get(); i != 0 {
		t.Fatal("a 200 ms sound must not interrupt")
	}
	c.voice(700)
	if _, i, _ := c.rec.get(); i != 1 {
		t.Fatalf("interrupts = %d", i)
	}
	c.quiet(800)
	eventually(t, "second answer", func() bool { return len(c.lines()) >= 4 })
	got := c.lines()
	cut := strings.TrimPrefix(got[2], "assistant: ")
	if !strings.HasSuffix(cut, " …") || !strings.HasPrefix(longAnswer, strings.TrimSuffix(cut, " …")) || runeCount(cut) < 20 || runeCount(cut) > 70 {
		t.Fatalf("heard part = %q", cut)
	}
	ms := f.request(1)
	if roles(ms) != "system,user,assistant,user,assistant,user,system" || ms[4]["content"] != cut || ms[5]["content"] != "ඕඩර් ගැන කියන්න" || !strings.Contains(ms[6]["content"].(string), "රිපෝට් එකකුත් එවනවා.") {
		t.Fatalf("messages = %v, want the heard part %q", ms, cut)
	}
}

// duckLog records when her voice is made softer (true) and loud again (false).
type duckLog struct {
	mu  sync.Mutex
	log []bool
}

func (d *duckLog) set(on bool) { d.mu.Lock(); d.log = append(d.log, on); d.mu.Unlock() }
func (d *duckLog) String() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return fmt.Sprint(d.log)
}

// longReply is a call in which she has been explaining something for a second, with what was sent so far.
func longReply(t *testing.T, second string) (*testCall, *duckLog, int) {
	t.Helper()
	f := newFakeChain(t)
	f.live = func(turn, _ int) (string, bool) { return []string{"මොනවද?", second}[min(turn, 1)], false }
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{words: wordsOf(longAnswer)}
		}
		return fakeAnswer{words: []string{"හරි සර්."}}
	}
	c := newTestCall(t, f, nil)
	d := &duckLog{}
	c.a.OnDuck = d.set
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(700)
	total := runeCount(longAnswer) * fakeSamplesPerRune
	eventually(t, "whole reply made", func() bool { n, _, _ := c.rec.get(); return n == before+total })
	c.quiet(1000)
	return c, d, before + total
}

// A noise doesn't stop her: she is softer while it is checked, and nothing is cut or said twice.
func TestCascadeNoiseDoesNotStopHer(t *testing.T) {
	c, d, sent := longReply(t, "")
	c.talk(800)
	if d.String() != "[true]" {
		t.Fatalf("softer = %v", d)
	}
	c.quiet(1200)
	eventually(t, "full volume", func() bool { return d.String() == "[true false]" })
	n, i, _ := c.rec.get()
	if st := c.a.VoiceStats(); i != 0 || n != sent || st["kept_talking"] != 1 || st["resumed"] != 0 || st["noise_ignored"] != 1 {
		t.Fatalf("interrupts = %d, sent %d of %d, stats = %v", i, n, sent, st)
	}
	if r, _, _ := c.f.count(); r != 1 {
		t.Fatalf("requests = %d", r)
	}
}

// A voice over hers stops her before the caller has finished. If it had no words after all, she goes on from the start of a phrase.
func TestCascadeVoiceStopsHer(t *testing.T) {
	c, d, sent := longReply(t, "")
	c.voice(400)
	if _, i, _ := c.rec.get(); i != 0 {
		t.Fatal("stopped too early")
	}
	c.voice(400)
	if _, i, _ := c.rec.get(); i != 1 || d.String() != "[true false]" {
		t.Fatalf("interrupts = %d, softer = %v", i, d)
	}
	c.quiet(1200)
	eventually(t, "going on", func() bool { n, _, _ := c.rec.get(); return n > sent })
	if st := c.a.VoiceStats(); st["resumed"] != 1 || st["kept_talking"] != 0 {
		t.Fatalf("stats = %v", st)
	}
}

// Any other sound stops her only when it goes on for long.
func TestCascadeLongSoundStopsHer(t *testing.T) {
	c, _, _ := longReply(t, "")
	c.talk(1000)
	if _, i, _ := c.rec.get(); i != 0 {
		t.Fatal("stopped too early")
	}
	c.talk(500)
	if _, i, _ := c.rec.get(); i != 1 {
		t.Fatalf("interrupts = %d", i)
	}
}

// Short words stop her at the first pause, as soon as they are recognised.
func TestCascadeWordsStopHer(t *testing.T) {
	c, d, _ := longReply(t, "ගාණ කීයද?")
	c.talk(400)
	if _, i, _ := c.rec.get(); i != 0 {
		t.Fatal("stopped before it was known to be words")
	}
	c.quiet(450)
	if _, i, _ := c.rec.get(); i != 1 || d.String() != "[true false]" {
		t.Fatalf("interrupts = %d, softer = %v", i, d)
	}
	c.quiet(500)
	eventually(t, "answer", func() bool { return len(c.lines()) >= 4 })
	if got := c.lines(); !strings.HasSuffix(got[2], " …") || got[3] != "user: ගාණ කීයද?" {
		t.Fatalf("call log = %v", got)
	}
}

func TestCascadeToolRoundTrip(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{tools: []llmCall{{"c1", "check_availability", `{"date":"2026-12-14"}`}}}
		}
		return fakeAnswer{words: []string{"හෙට ", "දහයට ", "පුළුවන්."}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(700)
	fc := c.tool()
	if fc.Name != "check_availability" || fc.Args["date"] != "2026-12-14" {
		t.Fatalf("tool call = %+v", fc)
	}
	eventually(t, "answer with the result", func() bool { return strings.Contains(f.said(), "පුළුවන්.") })
	ms := f.request(1)
	if roles(ms) != "system,user,assistant,user,assistant,tool" || ms[4]["content"] != cannedLines["si"].look || ms[5]["tool_call_id"] != "c1" || ms[5]["content"] != `{"ok":true}` {
		t.Fatalf("messages = %v", ms)
	}
	eventually(t, "call log", func() bool { return len(c.lines()) == 3 })
	if got := c.lines()[2]; got != "assistant: "+cannedLines["si"].look+" හෙට දහයට පුළුවන්." {
		t.Fatalf("call log = %q", got)
	}
}

// The agent has already answered and only saves the lead: no second answer, and the next turn knows the lead was saved.
func TestCascadeRecordOnlyTool(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{words: []string{"හරි සර්, ", "ස්තූතියි."}, tools: []llmCall{{"c1", "capture_lead", `{"name":"K"}`}}}
		}
		return fakeAnswer{words: []string{"හරි."}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(700)
	c.tool()
	eventually(t, "reply to finish", func() bool { return len(c.lines()) == 3 })
	c.quiet(200)
	if r, _, _ := f.count(); r != 1 {
		t.Fatalf("requests = %d, want no second round", r)
	}
	c.talk(400)
	c.quiet(700)
	eventually(t, "second turn", func() bool { r, _, _ := f.count(); return r == 2 })
	if ms := f.request(1); roles(ms) != "system,user,assistant,user,assistant,tool,user" || ms[5]["content"] != `{"ok":true}` {
		t.Fatalf("messages = %v", ms)
	}
}

// A tool must not run for an early answer that is thrown away.
func TestCascadeToolWaitsForTheCaller(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(int, map[string]any) fakeAnswer {
		return fakeAnswer{tools: []llmCall{{"c1", "create_order", `{}`}}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(460)
	c.talk(300)
	if r, _, _ := f.count(); r != 1 {
		t.Fatalf("requests = %d, the early answer should have been asked for", r)
	}
	select {
	case fc := <-c.tools:
		t.Fatalf("%s ran although the caller was still talking", fc.Name)
	default:
	}
}

// end_call without words: a goodbye is said first, and it can't be interrupted.
func TestCascadeEndCall(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(int, map[string]any) fakeAnswer { return fakeAnswer{tools: []llmCall{{"c1", "end_call", ""}}} }
	c := newTestCall(t, f, nil)
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(640)
	if fc := c.tool(); fc.Name != "end_call" {
		t.Fatal(fc.Name)
	}
	eventually(t, "goodbye", func() bool { n, _, _ := c.rec.get(); return n > before })
	if !c.a.IsModelSpeaking() {
		t.Fatal("end_call must be able to wait for the goodbye")
	}
	c.talk(500)
	if _, i, _ := c.rec.get(); i != 0 {
		t.Fatal("the goodbye was interrupted")
	}
	if r, _, _ := f.count(); r != 1 {
		t.Fatalf("requests = %d", r)
	}
	c.a.Close()
	if got := c.lines(); len(got) != 3 || !strings.HasPrefix(got[2], "assistant: බොහොම") {
		t.Fatalf("call log after hanging up = %v", got)
	}
}

func TestCascadeGreetingCachedAndInterrupted(t *testing.T) {
	f := newFakeChain(t)
	greeting := "ආයුබෝවන්, මේ බිල්ඩ්ස්ටාර්ට් එකෙන් කතා කරන්නේ. මම හසිනි. මොකක්ද දැනගන්න ඕනේ?"
	set := func(o *CascadeOptions) { o.Greeting = greeting; o.Config.Speed = 1.1 }
	c := newTestCall(t, f, set)
	c.answer()
	n1, _, _ := c.rec.get()
	if want := runeCount(greeting) * fakeSamplesPerRune * 10 / 11; n1 < want*97/100 || n1 > want*103/100 {
		t.Fatalf("greeting at 1.1x = %d samples, want about %d", n1, want)
	}
	eventually(t, "fixed lines", func() bool { return spokenLines.get(c.a.tts.cacheKey(cannedLines["si"].bye)) != nil })
	c.a.Close()
	chars := runeCount(f.said())

	c = newTestCall(t, f, set)
	if err := c.a.Start(); err != nil {
		t.Fatal(err)
	}
	c.a.TriggerGreeting()
	eventually(t, "cached greeting", func() bool { n, _, _ := c.rec.get(); return n > n1*9/10 })
	if runeCount(f.said()) != chars {
		t.Fatal("the second call paid for the greeting again")
	}
	c.voice(700)
	if _, i, _ := c.rec.get(); i != 1 {
		t.Fatal("the greeting can be interrupted")
	}
	if c.a.VoiceStats()["tts_chars"] != 0 {
		t.Fatalf("stats = %v", c.a.VoiceStats())
	}
}

func TestCascadeOutgoingWaitsForAnswer(t *testing.T) {
	f := newFakeChain(t)
	c := newTestCall(t, f, func(o *CascadeOptions) { o.DeferStart = true; o.Greeting = "" })
	if err := c.a.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	f.mu.Lock()
	conns := f.ttsConns + len(f.setups)
	f.mu.Unlock()
	if conns != 0 {
		t.Fatal("an unanswered outgoing call must cost nothing")
	}
	c.answer()
	if !strings.Contains(f.said(), "Hello") {
		t.Fatalf("said %q", f.said())
	}
}

func TestCascadeSilence(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		switch n {
		case 0:
			return fakeAnswer{words: []string{"සර්, ", "ඉන්නවද?"}}
		case 1:
			return fakeAnswer{words: []string{"හලෝ?"}}
		}
		return fakeAnswer{words: []string{"සුබ දවසක්."}, tools: []llmCall{{"c9", "end_call", "{}"}}}
	}
	c := newTestCall(t, f, func(o *CascadeOptions) { o.Config.TurnTimeoutS = 3 })
	c.answer()
	start := time.Now()
	eventually(t, "first check", func() bool { r, _, _ := f.count(); return r == 1 })
	if d := time.Since(start); d < 2500*time.Millisecond || d > 3500*time.Millisecond {
		t.Fatalf("first check after %v", d)
	}
	for i := 2; i <= 3; i++ {
		eventually(t, "next check", func() bool { r, _, _ := f.count(); return r == i })
	}
	if fc := c.tool(); fc.Name != "end_call" {
		t.Fatal(fc.Name)
	}
	ms := f.request(2)
	if last := ms[len(ms)-1]["content"].(string); !strings.Contains(last, "goodbye") {
		t.Fatalf("third cue = %q", last)
	}
}

func TestCascadeModelRetryAndFallback(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n < 2 {
			return fakeAnswer{status: 503}
		}
		if n == 2 {
			return fakeAnswer{words: []string{"හරි."}}
		}
		return fakeAnswer{status: 500}
	}
	c := newTestCall(t, f, nil)
	fb := &fakeVoice{}
	talk := make(chan string, 1)
	c.a.Fallback = func(mid bool, said string) VoiceAgent {
		if !mid {
			t.Error("this is a mid-call fallback")
		}
		talk <- said
		return fb
	}
	c.answer()
	c.talk(400)
	c.quiet(700)
	eventually(t, "answer from the second model", func() bool { return strings.Contains(f.said(), "හරි.") })
	if f.requests[2]["model"] != "openai/gpt-6.1-terra" {
		t.Fatalf("third try went to %v", f.requests[2]["model"])
	}
	c.talk(400)
	c.quiet(700)
	select {
	case said := <-talk:
		if !strings.Contains(said, "Caller: හලෝ") || !strings.Contains(said, "Agent: හරි.") {
			t.Fatalf("conversation handed over = %q", said)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no fallback")
	}
	eventually(t, "fallback running", func() bool { return fb.started.Load() && fb.triggered.Load() })
	if st := c.a.VoiceStats(); st["fallback"] != "gemini" || st["fallback_reason"] != "model_failed" || GoodbyeWait(c.a) != 2500*time.Millisecond {
		t.Fatalf("stats = %v", st)
	}
	c.a.Close()
	if !fb.closed.Load() {
		t.Fatal("closing must close the fallback")
	}
}

func TestCascadeVoiceRetryAndFallback(t *testing.T) {
	f := newFakeChain(t)
	f.ttsDrop = func(conn int) bool { return conn == 0 } // the first connection fails, its text is said again on the next
	c := newTestCall(t, f, nil)
	c.answer()
	if !strings.Contains(f.said(), "ආයුබෝවන්") {
		t.Fatalf("said %q", f.said())
	}

	f = newFakeChain(t)
	f.ttsDrop = func(int) bool { return true }
	c = newTestCall(t, f, nil)
	fb := &fakeVoice{}
	c.a.Fallback = func(mid bool, _ string) VoiceAgent {
		if mid {
			t.Error("the greeting failed: the fallback must greet")
		}
		return fb
	}
	if err := c.a.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "fallback", func() bool { return fb.started.Load() })
	c.a.TriggerGreeting()
	eventually(t, "fallback greeting", func() bool { return fb.triggered.Load() })
	if !fb.IsEnabled() || c.a.VoiceStats()["fallback_reason"] != "voice_failed" {
		t.Fatalf("stats = %v", c.a.VoiceStats())
	}
}

// A person takes over: the agent is silent at once and doesn't answer; switched on again, it does.
func TestCascadeTakeover(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(int, map[string]any) fakeAnswer { return fakeAnswer{words: wordsOf(longAnswer)} }
	c := newTestCall(t, f, nil)
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(700)
	eventually(t, "reply", func() bool { n, _, _ := c.rec.get(); return n > before })
	c.a.SetEnabled(false)
	eventually(t, "silence", func() bool { _, i, _ := c.rec.get(); return i == 1 && !c.a.IsModelSpeaking() })
	n, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(800)
	if m, _, _ := c.rec.get(); m != n {
		t.Fatal("spoke during the takeover")
	}
	c.a.SetEnabled(true)
	c.talk(400)
	c.quiet(700)
	eventually(t, "reply again", func() bool { m, _, _ := c.rec.get(); return m > n })
}

func TestCascadeTamil(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(int, int) (string, bool) {
		return "எனக்கு சிங்களம் தெரியாது", false
	}
	f.brain = func(int, map[string]any) fakeAnswer {
		return fakeAnswer{words: []string{"சரி ", "சார், ", "தமிழ்ல ", "பேசலாம்."}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(700)
	eventually(t, "reply", func() bool { n, _, _ := c.rec.get(); return n > before })
	eventually(t, "Tamil ears", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		last := f.setups[len(f.setups)-1]["setup"].(map[string]any)["inputAudioTranscription"].(map[string]any)
		return fmt.Sprint(last["languageCodes"]) == "[ta-IN]" && strings.Contains(f.ttsURL, "language_code=ta")
	})
}

func TestCascadeSystemCue(t *testing.T) {
	f := newFakeChain(t)
	c := newTestCall(t, f, nil)
	c.answer()
	c.a.SendSystemCue("30 seconds left")
	c.talk(400)
	c.quiet(700)
	eventually(t, "request", func() bool { r, _, _ := f.count(); return r == 1 })
	if ms := f.request(0); roles(ms) != "system,user,assistant,system,user" || ms[3]["content"] != "30 seconds left" {
		t.Fatalf("messages = %v", ms)
	}
	if _, i, _ := c.rec.get(); i != 0 {
		t.Fatal("a cue must not interrupt")
	}
}

// The call answers and hangs up while holding the lock that playing audio needs. Neither may wait for the agent.
func TestCascadeNeverBlocksTheCall(t *testing.T) {
	f := newFakeChain(t)
	c := newTestCall(t, f, nil)
	var media sync.Mutex
	c.a.FeedAudio = func([]float32) { media.Lock(); defer media.Unlock() }
	_ = c.a.Start()
	media.Lock()
	start := time.Now()
	c.a.TriggerGreeting()
	time.Sleep(500 * time.Millisecond) // the loop is now stuck in FeedAudio
	c.a.SendSystemCue("x")
	c.a.IsModelSpeaking()
	c.a.Close()
	if d := time.Since(start); d > 700*time.Millisecond {
		t.Fatalf("blocked for %v", d)
	}
	media.Unlock()
}

// fakeVoice records what the fallback receives.
type fakeVoice struct {
	started, triggered, closed atomic.Bool
	enabled                    atomic.Bool
}

func (f *fakeVoice) Start() error              { f.started.Store(true); return nil }
func (f *fakeVoice) TriggerGreeting()          { f.triggered.Store(true) }
func (f *fakeVoice) FeedCallerAudio([]float32) {}
func (f *fakeVoice) SendSystemCue(string)      {}
func (f *fakeVoice) IsModelSpeaking() bool     { return false }
func (f *fakeVoice) SetEnabled(e bool)         { f.enabled.Store(e) }
func (f *fakeVoice) IsEnabled() bool           { return f.enabled.Load() }
func (f *fakeVoice) HasSpokenWithPeer() bool   { return false }
func (f *fakeVoice) Close()                    { f.closed.Store(true) }
func (f *fakeVoice) SetAudioCallbacks(func([]float32), func(), func(TranscriptMessage)) {
}

// The words come inside the tool call: they are spoken at once, the tool doesn't see them, and no second answer is needed.
func TestCascadeToolWithWords(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{tools: []llmCall{{"c1", "capture_lead", `{"say": "හරි කසුන්, \"ලොකු\" කඩයක්ද?", "name":"K"}`}}}
		}
		return fakeAnswer{tools: []llmCall{{"c2", "end_call", `{"x": 1, "say": "සුබ දවසක්!"}`}}} // not the first field
	}
	f.live = func(int, int) (string, bool) { return "හරි, ස්තූතියි", false }
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(700)
	if fc := c.tool(); fc.Args["name"] != "K" || fc.Args["say"] != nil {
		t.Fatalf("tool got %v", fc.Args)
	}
	eventually(t, "reply", func() bool { return len(c.lines()) == 3 })
	if got := c.lines()[2]; got != `assistant: හරි කසුන්, "ලොකු" කඩයක්ද?` {
		t.Fatalf("said %q", got)
	}
	c.talk(400)
	c.quiet(700)
	if fc := c.tool(); fc.Name != "end_call" {
		t.Fatal(fc.Name)
	}
	if r, _, _ := f.count(); r != 2 || !strings.Contains(f.said(), "සුබ දවසක්!") || strings.Contains(f.said(), "ස්තූතියි") {
		t.Fatalf("requests = %d, said %q", r, f.said())
	}
	ms := f.request(1)
	call := ms[4]["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if ms[4]["content"] != "" || !strings.Contains(call, `\"ලොකු\" කඩයක්ද?`) || !strings.Contains(call, `"name":"K"`) {
		t.Fatalf("history = %v", ms[4])
	}
}

// A late first word: the question goes out a second time and the faster answer is used, once.
func TestCascadeSlowModelIsAskedAgain(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{words: []string{"slow."}, delay: 2500 * time.Millisecond}
		}
		return fakeAnswer{words: []string{"fast."}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(2000)
	eventually(t, "answer", func() bool { return strings.Contains(f.said(), "fast.") })
	c.quiet(1500)
	if r, _, _ := f.count(); r != 2 || strings.Contains(f.said(), "slow.") {
		t.Fatalf("requests = %d, said %q", r, f.said())
	}
}

// The model says goodbye but forgets end_call: the call still ends, unless the caller goes on talking.
func TestCascadeGoodbyeWithoutEndCall(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 1 {
			return fakeAnswer{words: []string{"ඔව්, කියන්න."}}
		}
		return fakeAnswer{tools: []llmCall{{"c1", "capture_lead", `{"say":"ස්තූතියි, සුබ දවසක්!"}`}}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(2500)
	if fc := c.tool(); fc.Name != "capture_lead" {
		t.Fatal(fc.Name)
	}
	c.talk(400) // one more question: not over yet
	c.quiet(5000)
	select {
	case fc := <-c.tools:
		t.Fatalf("unexpected %s", fc.Name)
	default:
	}
	c.talk(400)
	c.quiet(700)
	if fc := c.tool(); fc.Name != "capture_lead" {
		t.Fatal(fc.Name)
	}
	start := time.Now()
	c.quiet(4000)
	if fc := c.tool(); fc.Name != "end_call" || time.Since(start) < 3*time.Second {
		t.Fatalf("%s after %v", fc.Name, time.Since(start))
	}
}

// Asking something and hanging up in the same breath is a mistake of the model: she asks, and stays on the line.
func TestCascadeNeverEndsWithAQuestion(t *testing.T) {
	f := newFakeChain(t)
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{tools: []llmCall{{"c1", "end_call", `{"aloud":"සොරි Sir, ආයෙත් කියන්න පුළුවන්ද?"}`}}}
		}
		return fakeAnswer{tools: []llmCall{{"c2", "end_call", `{"aloud":"ස්තූතියි Sir, සුබ දවසක්!"}`}}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(2500)
	select {
	case fc := <-c.tools:
		t.Fatalf("unexpected %s", fc.Name)
	default:
	}
	if !strings.Contains(f.said(), "ආයෙත් කියන්න") {
		t.Fatalf("said %q", f.said())
	}
	c.talk(400)
	c.quiet(700)
	if fc := c.tool(); fc.Name != "end_call" || len(fc.Args) != 0 {
		t.Fatal(fc)
	}
}

func TestCascadeOpeningLineIsNoGoodbye(t *testing.T) {
	f := newFakeChain(t)
	c := newTestCall(t, f, func(o *CascadeOptions) { o.Greeting = "Acme, ආයුබෝවන්!" })
	c.answer()
	c.quiet(6000)
	select {
	case fc := <-c.tools:
		t.Fatalf("unexpected %s", fc.Name)
	default:
	}
}

// A short, unclear answer to her question must not end the call: the model is asked again, and nothing of its goodbye is heard.
func TestCascadeMisheardAnswerKeepsTheCall(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(turn, _ int) (string, bool) {
		return []string{"මොබයිල් ෂොප් එකක්", "දැන්ම එනවා.", "හරි ස්තූතියි, තියන්නම්."}[min(turn, 2)], false
	}
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		switch n {
		case 0:
			return fakeAnswer{words: []string{"Messages විතරද, ", "calls එනවද?"}}
		case 1:
			return fakeAnswer{tools: []llmCall{{"c1", "end_call", `{"say":"පස්සේ කතා කරමු. සුබ දවසක්!"}`}}}
		case 2:
			return fakeAnswer{words: []string{"සොරි, ", "calls එනවද?"}}
		}
		return fakeAnswer{tools: []llmCall{{"c2", "end_call", `{"say":"ස්තූතියි!"}`}}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(2500)
	c.talk(400)
	c.quiet(2500)
	select {
	case fc := <-c.tools:
		t.Fatalf("unexpected %s", fc.Name)
	default:
	}
	if said := f.said(); !strings.Contains(said, "සොරි") || strings.Contains(said, "සුබ දවසක්") {
		t.Fatalf("said %q", said)
	}
	if ms := f.request(2); ms[len(ms)-1]["content"] != stayCue {
		t.Fatalf("hint missing: %v", ms[len(ms)-1])
	}
	c.talk(400)
	c.quiet(700)
	if fc := c.tool(); fc.Name != "end_call" {
		t.Fatal(fc.Name)
	}
	if r, _, _ := f.count(); r != 4 {
		t.Fatalf("requests = %d", r)
	}
	if ms := f.request(3); strings.Contains(fmt.Sprint(ms), stayCue) {
		t.Fatal("the hint must not stay in the history")
	}
}

// "ඔව්" while she explains something: she goes on with her sentence. Nothing is answered or lost.
func TestCascadeListeningCallerDoesNotStopHer(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(turn, _ int) (string, bool) {
		return []string{"මොනවද?", "ඔව්.", "හරි මිස්", "ගාණ කීයද?"}[min(turn, 3)], false
	}
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{words: wordsOf(longAnswer)}
		}
		return fakeAnswer{words: []string{"මේක කියන්න ඕනේ නැහැ."}, delay: 50 * time.Millisecond}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	before, _, _ := c.rec.get()
	c.talk(400)
	c.quiet(700)
	total := runeCount(longAnswer) * fakeSamplesPerRune
	eventually(t, "whole reply made", func() bool { n, _, _ := c.rec.get(); return n == before+total })
	for k := 1; k <= 2; k++ {
		c.quiet(800)
		c.talk(400)
		c.quiet(1000)
		if st := c.a.VoiceStats(); st["resumed"] != 0 || st["interrupted"] != 0 || st["kept_talking"] != k || st["listening"] != k || st["caller_turns"] != 1 {
			t.Fatalf("after %d: stats = %v", k, st)
		}
	}
	if got := c.lines(); len(got) != 2 {
		t.Fatalf("call log = %v", got)
	}
	c.quiet(500)
	c.talk(500) // a real question still stops her
	c.quiet(900)
	eventually(t, "answer", func() bool { return len(c.lines()) >= 4 })
	if got := c.lines(); !strings.HasSuffix(got[2], " …") || got[3] != "user: ගාණ කීයද?" {
		t.Fatalf("call log = %v", got)
	}
	n, _, _ := f.count()
	if ms := f.request(n - 1); ms[len(ms)-2]["content"] != "ගාණ කීයද?" || strings.Contains(fmt.Sprint(ms), "කියන්න ඕනේ නැහැ") {
		t.Fatalf("messages = %v", ms)
	}
}

// "ඔව්" in the middle of her closing question is the answer to it.
func TestCascadeEarlyYesIsAnAnswer(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(turn, _ int) (string, bool) {
		return []string{"මොනවද?", "ඔව්."}[min(turn, 1)], false
	}
	f.brain = func(n int, _ map[string]any) fakeAnswer {
		if n == 0 {
			return fakeAnswer{words: wordsOf("හරි. මේ ගැන තව විස්තර ටිකක් දැන්ම ඔයාට WhatsApp එකෙන් එවන්න පුළුවන් නම් ඒක ඔයාට ලේසි වෙයිද?")}
		}
		return fakeAnswer{words: []string{"එවන්නම්."}}
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(2200)
	c.talk(400)
	c.quiet(1000)
	eventually(t, "answer", func() bool { return strings.Contains(f.said(), "එවන්නම්.") && len(c.lines()) >= 4 })
	if st := c.a.VoiceStats(); st["listening"] != 0 || st["caller_turns"] != 2 {
		t.Fatalf("stats = %v", st)
	}
}

// After an unfinished sentence the caller gets a little longer before she answers; a finished one is answered as fast as before.
func TestCascadeWaitsForTheRestOfASentence(t *testing.T) {
	f := newFakeChain(t)
	f.live = func(turn, _ int) (string, bool) {
		return []string{"මගේ", "මගේ ගාණ කීයද?"}[min(turn, 1)], false
	}
	c := newTestCall(t, f, nil)
	c.answer()
	c.talk(400)
	c.quiet(840) // longer than the usual 600 ms
	c.talk(500)
	c.quiet(900)
	eventually(t, "answer", func() bool { return len(c.lines()) >= 2 })
	if got := c.lines(); got[1] != "user: මගේ ගාණ කීයද?" {
		t.Fatalf("call log = %v", got)
	}
	if st := c.a.VoiceStats(); st["caller_turns"] != 1 || st["reply_ms_p50"].(int) > 750 {
		t.Fatalf("stats = %v", st)
	}
}

// A line that was interrupted at its very start never brings back the end of the line before it.
func TestCascadeGoesBackOnlyInItsOwnLine(t *testing.T) {
	a := NewCascadeAgent(CascadeOptions{Config: CascadeConfig{VoiceID: "v"}, Greeting: "x"}, nil)
	a.Close()
	tone := func(ms int, v float32) []float32 {
		p := make([]float32, ms*16)
		for i := range p {
			p[i] = v * float32(1-2*(i%2))
		}
		return p
	}
	before := append(tone(1000, .2), append(tone(200, 0), tone(500, .2)...)...)
	for _, c := range []struct {
		this  []float32
		again int // ms
	}{{tone(400, .2), 400}, {append(tone(300, .2), append(tone(200, 0), tone(400, .2)...)...), 440}} {
		r := a.newReply()
		r.line = &spokenLine{text: "y", fed: len(c.this)}
		a.reply, a.tail, a.playUntil = r, append(append([]float32(nil), before...), c.this...), time.Now().Add(-time.Millisecond)
		a.interrupt()
		if got := len(r.again) / 16; got != c.again {
			t.Errorf("again = %d ms, want %d", got, c.again)
		}
	}
}

// The live ears hear no words and the backup can't be asked (its daily limit is used up): a noise over her voice is still only
// a noise, but a clear voice was the caller, who is asked to say it again.
func TestCascadeNoiseWithoutABackup(t *testing.T) {
	c, d, sent := longReply(t, "")
	c.f.mu.Lock()
	c.f.clip = func(int) (int, string) { return 429, "" }
	c.f.mu.Unlock()
	c.talk(400)
	eventually(t, "full volume", func() bool { c.quiet(100); return d.String() == "[true false]" })
	if n, i, _ := c.rec.get(); i != 0 || n != sent || c.a.VoiceStats()["stt_unheard"] != 0 {
		t.Fatalf("interrupts = %d, sent %d of %d, stats = %v", i, n, sent, c.a.VoiceStats())
	}
	c.voice(800)
	eventually(t, "question to repeat", func() bool { c.quiet(100); r, _, _ := c.f.count(); return r == 2 })
	if _, i, _ := c.rec.get(); i != 1 || c.a.VoiceStats()["stt_unheard"] != 1 {
		t.Fatalf("interrupts = %d, stats = %v", i, c.a.VoiceStats())
	}
}

// A second noise begins just as she has finished a part, so the next part waits. It must be said once both were only noise.
func TestCascadeWaitingPartIsNotForgotten(t *testing.T) {
	a := NewCascadeAgent(CascadeOptions{Config: CascadeConfig{VoiceID: "v"}, Greeting: "x"}, nil)
	a.Close()
	r := a.newReply()
	r.active, r.hold, r.thinking, r.line = true, true, true, &spokenLine{text: "y"}
	r.unplayed = make([]float32, 8000)
	a.reply, a.unsure = r, true
	a.turn = &callerTurn{}
	if a.keepTalking(); !r.hold || !a.unsure {
		t.Fatal("a sound that is still going on decides")
	}
	a.turn = nil
	if a.keepTalking(); r.hold || a.unsure || len(r.unplayed) != 0 {
		t.Fatalf("hold = %v, unsure = %v, still waiting = %d", r.hold, a.unsure, len(r.unplayed))
	}
}
