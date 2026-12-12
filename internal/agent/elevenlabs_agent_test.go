package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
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

func TestParseElevenLabsVoiceModel(t *testing.T) {
	cases := []struct {
		in, id, fb string
		ok         bool
	}{
		{"elevenlabs:agent_123:Orus", "agent_123", "Orus", true},
		{"elevenlabs:agent_123", "agent_123", "", true},
		{"elevenlabs:agent_123:Orus:1.5", "agent_123", "Orus", true},
		{"elevenlabs::Orus", "", "", false},
		{"Aoede", "", "", false},
		{"", "", "", false},
		{"models/gemini-3.1-flash-live-preview", "", "", false},
	}
	for _, c := range cases {
		id, fb, ok := ParseElevenLabsVoiceModel(c.in)
		if id != c.id || fb != c.fb || ok != c.ok {
			t.Errorf("%q → (%q,%q,%v), want (%q,%q,%v)", c.in, id, fb, ok, c.id, c.fb, c.ok)
		}
	}
}

func TestStripEmotionTags(t *testing.T) {
	cases := []struct {
		in, out string
		n       int
	}{
		{"[pleased] නියමයි සර්!", "නියමයි සර්!", 1},
		{"ඔව් සර් [understanding] මට තේරෙනවා.", "ඔව් සර් මට තේරෙනවා.", 1},
		{"No tags here.", "No tags here.", 0},
		{"[laughs softly] ok [pleased] done", "ok done", 2},
	}
	for _, c := range cases {
		out, n := StripEmotionTags(c.in)
		if out != c.out || n != c.n {
			t.Errorf("%q → (%q,%d), want (%q,%d)", c.in, out, n, c.out, c.n)
		}
	}
}

// fakeEL is a minimal ElevenLabs: signed-URL endpoint + conversation WebSocket driven by the test.
type fakeEL struct {
	srv       *httptest.Server
	conns     chan *websocket.Conn
	initVars  chan map[string]any
	fromAgent chan map[string]any
	signedErr bool
}

func newFakeEL(t *testing.T) *fakeEL {
	f := &fakeEL{conns: make(chan *websocket.Conn, 1), initVars: make(chan map[string]any, 1), fromAgent: make(chan map[string]any, 500)}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/convai/conversation/get-signed-url", func(w http.ResponseWriter, r *http.Request) {
		if f.signedErr || r.Header.Get("xi-api-key") != "test-key" || r.URL.Query().Get("agent_id") != "agent_x" {
			http.Error(w, "nope", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"signed_url": "ws" + strings.TrimPrefix(f.srv.URL, "http") + "/ws"})
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ctx := context.Background()
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var init map[string]any
		_ = json.Unmarshal(data, &init)
		f.initVars <- init
		writeJSON(t, c, map[string]any{"type": "conversation_initiation_metadata", "conversation_initiation_metadata_event": map[string]any{
			"conversation_id": "conv_1", "agent_output_audio_format": "pcm_16000", "user_input_audio_format": "pcm_16000"}})
		f.conns <- c
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var m map[string]any
			if json.Unmarshal(data, &m) == nil {
				f.fromAgent <- m
			}
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func writeJSON(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	b, _ := json.Marshal(v)
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Logf("fake write: %v", err)
	}
}

func audioEvent(eventID int, samples int) map[string]any {
	pcm := make([]float32, samples)
	for i := range pcm {
		pcm[i] = 0.1
	}
	return map[string]any{"type": "audio", "audio_event": map[string]any{
		"audio_base_64": base64.StdEncoding.EncodeToString(media.PCMFloat32ToInt16LE(pcm)), "event_id": eventID}}
}

// waitFor reads agent→server messages until pred matches.
func (f *fakeEL) waitFor(t *testing.T, what string, pred func(map[string]any) bool) map[string]any {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-f.fromAgent:
			if pred(m) {
				return m
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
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
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

func TestElevenLabsAgentConversation(t *testing.T) {
	f := newFakeEL(t)
	rec := &recorder{}
	var toolCalls atomic.Int32
	ea := NewElevenLabsAgent(ElevenLabsConfig{APIKey: "test-key", AgentID: "agent_x", BaseURL: f.srv.URL,
		DynamicVariables: map[string]string{"live_call_context": "[LIVE CALL CONTEXT]\nx\n", "first_message": "හෙලෝ"}}, nil)
	ea.SetAudioCallbacks(rec.feed, rec.intr, rec.tr)
	ea.OnToolCall = func(ctx context.Context, fc FunctionCall) (map[string]any, error) {
		toolCalls.Add(1)
		if fc.Name != "check_availability" || fc.Args["date"] != "2026-12-14" {
			t.Errorf("unexpected tool call %+v", fc)
		}
		return map[string]any{"slots": []string{"10:00"}}, nil
	}
	if err := ea.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer ea.Close()

	init := <-f.initVars
	if init["type"] != "conversation_initiation_client_data" {
		t.Fatalf("first message = %v", init["type"])
	}
	vars, _ := init["dynamic_variables"].(map[string]any)
	if vars["first_message"] != "හෙලෝ" || !strings.HasPrefix(vars["live_call_context"].(string), "[LIVE CALL CONTEXT]") {
		t.Fatalf("dynamic variables = %v", vars)
	}
	c := <-f.conns

	// Greeting audio while ringing is held back until the call is answered.
	writeJSON(t, c, audioEvent(1, 1600))
	time.Sleep(100 * time.Millisecond)
	if n, _, _ := rec.get(); n != 0 {
		t.Fatalf("greeting played before answer: %d samples", n)
	}
	ea.TriggerGreeting()
	eventually(t, "greeting played after answer", func() bool { n, _, _ := rec.get(); return n == 1600 })
	if !ea.IsModelSpeaking() {
		t.Error("should be speaking while the greeting plays")
	}

	// Caller audio goes up as user_audio_chunk.
	ea.FeedCallerAudio(make([]float32, 320))
	f.waitFor(t, "user_audio_chunk", func(m map[string]any) bool { _, ok := m["user_audio_chunk"]; return ok })
	if !ea.HasSpokenWithPeer() {
		t.Error("HasSpokenWithPeer should be true after caller audio")
	}

	// ping → pong with the same event id.
	writeJSON(t, c, map[string]any{"type": "ping", "ping_event": map[string]any{"event_id": 7, "ping_ms": 20}})
	f.waitFor(t, "pong", func(m map[string]any) bool { return m["type"] == "pong" && m["event_id"] == float64(7) })

	// Transcripts: tags removed and counted.
	writeJSON(t, c, map[string]any{"type": "user_transcript", "user_transcription_event": map[string]any{"user_transcript": "හෙට පුළුවන්ද?", "event_id": 2}})
	writeJSON(t, c, map[string]any{"type": "agent_response", "agent_response_event": map[string]any{"agent_response": "[pleased] ඔව් සර්.", "event_id": 3}})
	eventually(t, "two transcripts", func() bool { _, _, tr := rec.get(); return len(tr) == 2 })
	_, _, tr := rec.get()
	if tr[0].Role != "user" || tr[1].Role != "assistant" || tr[1].Text != "ඔව් සර්." {
		t.Fatalf("transcripts = %+v", tr)
	}

	// Tool call → our handler → client_tool_result with a JSON string result.
	writeJSON(t, c, map[string]any{"type": "client_tool_call", "client_tool_call": map[string]any{
		"tool_name": "check_availability", "tool_call_id": "tc1", "parameters": map[string]any{"date": "2026-12-14"}, "event_id": 4, "expects_response": true}})
	res := f.waitFor(t, "client_tool_result", func(m map[string]any) bool { return m["type"] == "client_tool_result" })
	if res["tool_call_id"] != "tc1" || res["is_error"] != false || !strings.Contains(res["result"].(string), "10:00") {
		t.Fatalf("tool result = %v", res)
	}
	if toolCalls.Load() != 1 {
		t.Fatalf("tool calls = %d", toolCalls.Load())
	}

	// Barge-in: interruption flushes, and audio of the interrupted reply (event_id ≤ 5) is dropped.
	before, _, _ := rec.get()
	writeJSON(t, c, map[string]any{"type": "interruption", "interruption_event": map[string]any{"event_id": 5}})
	eventually(t, "interrupt", func() bool { _, i, _ := rec.get(); return i == 1 })
	writeJSON(t, c, audioEvent(5, 800))
	writeJSON(t, c, audioEvent(6, 800))
	eventually(t, "new reply audio", func() bool { n, _, _ := rec.get(); return n == before+800 })

	// Background info for the agent (30-second warning) goes as contextual_update.
	ea.SendSystemCue("wrap up")
	f.waitFor(t, "contextual_update", func(m map[string]any) bool { return m["type"] == "contextual_update" && m["text"] == "wrap up" })

	st := ea.VoiceStats()
	if st["provider"] != "elevenlabs" || st["conversation_id"] != "conv_1" || st["emotion_tags"] != 1 || st["agent_turns"] != 1 {
		t.Fatalf("stats = %v", st)
	}
	if _, has := st["fallback"]; has {
		t.Fatal("no fallback expected")
	}
	if GoodbyeWait(ea) != elevenLabsGoodbyeWait {
		t.Fatalf("goodbye wait = %v", GoodbyeWait(ea))
	}
}

// fakeVoice records what the fallback receives.
type fakeVoice struct {
	started, triggered, closed atomic.Bool
	enabled                    atomic.Bool
	feed                       func([]float32)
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
func (f *fakeVoice) SetAudioCallbacks(feed func([]float32), _ func(), _ func(TranscriptMessage)) {
	f.feed = feed
}

func TestElevenLabsFallbackWhenUnreachable(t *testing.T) {
	f := newFakeEL(t)
	f.signedErr = true
	fb := &fakeVoice{}
	var gotMid atomic.Bool
	ea := NewElevenLabsAgent(ElevenLabsConfig{APIKey: "test-key", AgentID: "agent_x", BaseURL: f.srv.URL}, nil)
	ea.SetAudioCallbacks(func([]float32) {}, func() {}, func(TranscriptMessage) {})
	ea.Fallback = func(midCall bool, _ string) VoiceAgent { gotMid.Store(midCall); return fb }
	if err := ea.Start(); err != nil {
		t.Fatalf("start with fallback should not fail: %v", err)
	}
	defer ea.Close()
	if !fb.started.Load() || gotMid.Load() {
		t.Fatalf("fallback started=%v midCall=%v", fb.started.Load(), gotMid.Load())
	}
	if fb.feed == nil || !fb.IsEnabled() {
		t.Fatal("fallback must get the call's audio callbacks and enabled state")
	}
	ea.TriggerGreeting()
	if !fb.triggered.Load() {
		t.Fatal("greeting must go to the fallback")
	}
	if st := ea.VoiceStats(); st["fallback"] != "gemini" {
		t.Fatalf("stats = %v", st)
	}
	if GoodbyeWait(ea) != 2500*time.Millisecond {
		t.Fatalf("fallback goodbye wait = %v", GoodbyeWait(ea))
	}
	ea.Close()
	if !fb.closed.Load() {
		t.Fatal("closing must close the fallback")
	}
}

func TestElevenLabsFallbackMidCall(t *testing.T) {
	f := newFakeEL(t)
	fb := &fakeVoice{}
	transcriptCh := make(chan string, 1)
	ea := NewElevenLabsAgent(ElevenLabsConfig{APIKey: "test-key", AgentID: "agent_x", BaseURL: f.srv.URL}, nil)
	ea.SetAudioCallbacks(func([]float32) {}, func() {}, func(TranscriptMessage) {})
	ea.Fallback = func(midCall bool, transcript string) VoiceAgent {
		if !midCall {
			t.Error("expected a mid-call fallback")
		}
		transcriptCh <- transcript
		return fb
	}
	if err := ea.Start(); err != nil {
		t.Fatal(err)
	}
	defer ea.Close()
	<-f.initVars
	c := <-f.conns
	ea.TriggerGreeting()
	writeJSON(t, c, map[string]any{"type": "user_transcript", "user_transcription_event": map[string]any{"user_transcript": "මට order එකක් දාන්න ඕන", "event_id": 1}})
	time.Sleep(100 * time.Millisecond)
	_ = c.Close(websocket.StatusInternalError, "boom")
	select {
	case tr := <-transcriptCh:
		if !strings.Contains(tr, "Caller: මට order එකක් දාන්න ඕන") {
			t.Fatalf("transcript passed to fallback = %q", tr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fallback not activated after the connection dropped")
	}
	eventually(t, "fallback greeting", func() bool { return fb.started.Load() && fb.triggered.Load() })
}

func TestElevenLabsDeferredStartConnectsOnAnswer(t *testing.T) {
	f := newFakeEL(t)
	ea := NewElevenLabsAgent(ElevenLabsConfig{APIKey: "test-key", AgentID: "agent_x", BaseURL: f.srv.URL, DeferStart: true}, nil)
	ea.SetAudioCallbacks(func([]float32) {}, func() {}, func(TranscriptMessage) {})
	defer ea.Close()
	if err := ea.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.initVars:
		t.Fatal("outbound call must not start the conversation while dialling")
	case <-time.After(200 * time.Millisecond):
	}
	ea.TriggerGreeting()
	select {
	case init := <-f.initVars:
		vars, _ := init["dynamic_variables"].(map[string]any)
		if vars["first_message"] != "Hello" {
			t.Fatalf("empty greeting should default to Hello, got %v", vars["first_message"])
		}
	case <-time.After(3 * time.Second):
		t.Fatal("conversation not started on answer")
	}
}
