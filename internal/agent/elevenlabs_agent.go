package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"wacalls/internal/voip/media"

	"github.com/coder/websocket"
)

// ElevenLabsAgent talks to an ElevenLabs Agents Platform agent over its WebSocket API. ElevenLabs listens (Scribe),
// thinks (the agent's LLM) and speaks (the agent's voice, e.g. the cloned Yasiru voice). Audio is 16 kHz PCM both
// ways, the same format the call pipeline uses, so no resampling is needed.
//
// Used only for agents whose voice_model is "elevenlabs:<agent id>:<fallback Gemini voice>[:<speed>]" (local-market agents of
// the global platform). If ElevenLabs can't be reached, or the line to it drops, the call continues on a Gemini Live
// agent built by Fallback.
type ElevenLabsAgent struct {
	cfg  ElevenLabsConfig
	log  *slog.Logger
	http *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wsMu   sync.Mutex
	ws     *websocket.Conn

	startOnce         sync.Once
	startErr          error
	readyCh           chan error
	ready             atomic.Bool
	closed            atomic.Bool
	enabled           atomic.Bool
	callActive        atomic.Bool
	greetingTriggered atomic.Bool
	hasSpokenWithPeer atomic.Bool

	audioInCh chan []float32

	// outMu orders everything on the way out: interruption cut-off, greeting buffer, playback clock.
	outMu         sync.Mutex
	dsp           *media.VoiceMasteringEngine
	outputLive    bool
	prewarm       []float32
	playUntil     time.Time
	lastInterrupt int64
	stretch       *timeStretcher // nil at normal speed
	flushTimer    *time.Timer

	statsMu        sync.Mutex
	conversationID string
	emotionTags    int
	agentTurns     int
	transcript     strings.Builder

	fbMu           sync.Mutex
	fallback       VoiceAgent
	fallbackReason string

	inFlightMu sync.Mutex
	inFlight   map[string]context.CancelFunc

	FeedAudio    func(pcm []float32)
	OnInterrupt  func()
	OnTranscript func(msg TranscriptMessage)
	OnToolCall   func(ctx context.Context, call FunctionCall) (map[string]any, error)
	// Fallback builds a Gemini Live agent when ElevenLabs can't be used. midCall reports a drop during the
	// conversation; transcript is what was said so far (so the fallback can continue instead of starting over).
	Fallback func(midCall bool, transcript string) VoiceAgent
}

type ElevenLabsConfig struct {
	APIKey  string
	AgentID string
	// DynamicVariables are sent when the conversation starts (live_call_context, first_message).
	DynamicVariables map[string]string
	// DeferStart connects when the call is answered instead of while it rings (outbound calls: ElevenLabs bills
	// from the moment the conversation starts, and an unanswered outbound call could ring for a long time).
	DeferStart bool
	// Speed plays the voice faster without changing its pitch (1 = as generated, at most 1.5).
	Speed float64
	// BaseURL defaults to https://api.elevenlabs.io (tests point it at a fake server).
	BaseURL string
}

const (
	elevenLabsConnectTimeout = 6 * time.Second
	elevenLabsToolTimeout    = 10 * time.Second
	elevenLabsSampleRate     = 16000
	elevenLabsSendEvery      = 50 * time.Millisecond
	elevenLabsGoodbyeWait    = 8 * time.Second
	elevenLabsMaxSpeed       = 1.5
	// elevenLabsFlushAfter: with Speed > 1 the last few ms of a reply wait for more audio; play them after this gap.
	elevenLabsFlushAfter = 120 * time.Millisecond
)

var errNoFallback = errors.New("elevenlabs: no fallback configured")

// emotionTagRe matches audio tags such as "[laughs softly]" or "[pleased]" in agent text.
var emotionTagRe = regexp.MustCompile(`\[[^\[\]\n]{1,40}\]`)
var multiSpaceRe = regexp.MustCompile(`[ \t]{2,}`)

// StripEmotionTags removes audio tags from agent text (call logs never show them) and reports how many it removed.
func StripEmotionTags(text string) (string, int) {
	n := len(emotionTagRe.FindAllStringIndex(text, -1))
	if n == 0 {
		return strings.TrimSpace(text), 0
	}
	out := emotionTagRe.ReplaceAllString(text, "")
	out = multiSpaceRe.ReplaceAllString(out, " ")
	return strings.TrimSpace(out), n
}

func NewElevenLabsAgent(cfg ElevenLabsConfig, log *slog.Logger) *ElevenLabsAgent {
	if log == nil {
		log = slog.Default()
	}
	if strings.TrimSpace(cfg.BaseURL) == "" {
		cfg.BaseURL = "https://api.elevenlabs.io"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	ctx, cancel := context.WithCancel(context.Background())
	e := &ElevenLabsAgent{
		cfg:       cfg,
		log:       log.With("component", "elevenlabs", "el_agent", cfg.AgentID),
		http:      &http.Client{Timeout: elevenLabsConnectTimeout},
		ctx:       ctx,
		cancel:    cancel,
		readyCh:   make(chan error, 1),
		audioInCh: make(chan []float32, 100),
		dsp:       media.NewVoiceMasteringEngine(elevenLabsSampleRate),
		inFlight:  make(map[string]context.CancelFunc),
	}
	if cfg.Speed > 1 {
		e.stretch = newTimeStretcher(min(cfg.Speed, elevenLabsMaxSpeed))
	}
	e.enabled.Store(true)
	return e
}

func (e *ElevenLabsAgent) current() VoiceAgent {
	e.fbMu.Lock()
	defer e.fbMu.Unlock()
	return e.fallback
}

// ─────────────────────────── VoiceAgent ───────────────────────────

func (e *ElevenLabsAgent) Start() error {
	if fb := e.current(); fb != nil {
		return fb.Start()
	}
	if e.cfg.DeferStart && !e.greetingTriggered.Load() {
		return nil // connects in TriggerGreeting, when the call is answered
	}
	e.startOnce.Do(func() {
		if err := e.connect(); err != nil {
			e.log.Warn("elevenlabs: could not start the conversation; using the fallback voice", "err", err)
			e.startErr = e.activateFallback(false, "connect_failed")
		}
	})
	return e.startErr
}

func (e *ElevenLabsAgent) TriggerGreeting() {
	if fb := e.current(); fb != nil {
		fb.TriggerGreeting()
		return
	}
	if e.greetingTriggered.Swap(true) {
		return
	}
	e.callActive.Store(true)
	if e.cfg.DeferStart || !e.ready.Load() {
		go func() { _ = e.Start() }() // no-op if already started
	}
	go func() {
		time.Sleep(150 * time.Millisecond) // same short settle time as the Gemini greeting
		e.outMu.Lock()
		defer e.outMu.Unlock()
		buf := e.prewarm
		e.prewarm = nil
		e.outputLive = true
		if len(buf) > 0 && e.FeedAudio != nil && e.enabled.Load() {
			e.log.Info("elevenlabs: playing greeting prepared while ringing", "duration_ms", len(buf)*1000/elevenLabsSampleRate)
			e.extendPlayLocked(len(buf))
			e.FeedAudio(buf)
		}
	}()
}

func (e *ElevenLabsAgent) FeedCallerAudio(pcm16 []float32) {
	if fb := e.current(); fb != nil {
		fb.FeedCallerAudio(pcm16)
		return
	}
	if !e.enabled.Load() || e.closed.Load() || !e.callActive.Load() || len(pcm16) == 0 {
		return
	}
	e.hasSpokenWithPeer.Store(true)
	select {
	case e.audioInCh <- pcm16:
	default: // drop the oldest chunk rather than block the media path
		select {
		case <-e.audioInCh:
		default:
		}
		select {
		case e.audioInCh <- pcm16:
		default:
		}
	}
}

// SendSystemCue gives the agent background information without interrupting it (e.g. the 30-second warning).
func (e *ElevenLabsAgent) SendSystemCue(text string) {
	if fb := e.current(); fb != nil {
		fb.SendSystemCue(text)
		return
	}
	if text == "" || !e.ready.Load() || e.closed.Load() {
		return
	}
	e.send(map[string]any{"type": "contextual_update", "text": text})
}

// IsModelSpeaking is true while the agent's audio is still playing to the caller (ElevenLabs sends audio faster
// than real time, so this follows the playback clock rather than the arrival of audio).
func (e *ElevenLabsAgent) IsModelSpeaking() bool {
	if fb := e.current(); fb != nil {
		return fb.IsModelSpeaking()
	}
	e.outMu.Lock()
	defer e.outMu.Unlock()
	return time.Now().Before(e.playUntil)
}

func (e *ElevenLabsAgent) SetEnabled(enabled bool) {
	e.enabled.Store(enabled)
	if fb := e.current(); fb != nil {
		fb.SetEnabled(enabled)
	}
}

func (e *ElevenLabsAgent) IsEnabled() bool {
	if fb := e.current(); fb != nil {
		return fb.IsEnabled()
	}
	return e.enabled.Load()
}

func (e *ElevenLabsAgent) HasSpokenWithPeer() bool {
	if fb := e.current(); fb != nil && fb.HasSpokenWithPeer() {
		return true
	}
	return e.hasSpokenWithPeer.Load()
}

func (e *ElevenLabsAgent) SetAudioCallbacks(feed func(pcm []float32), onInterrupt func(), onTranscript func(TranscriptMessage)) {
	e.FeedAudio = feed
	e.OnInterrupt = onInterrupt
	e.OnTranscript = onTranscript
	if fb := e.current(); fb != nil {
		fb.SetAudioCallbacks(feed, onInterrupt, onTranscript)
	}
}

// GoodbyeWait: ElevenLabs delivers the goodbye faster than it plays, so end_call may wait longer for it to finish.
func (e *ElevenLabsAgent) GoodbyeWait() time.Duration {
	if fb := e.current(); fb != nil {
		return GoodbyeWait(fb)
	}
	return elevenLabsGoodbyeWait
}

// VoiceStats is added to call.completed (stored with the call for Superadmin: emotion use, fallbacks).
func (e *ElevenLabsAgent) VoiceStats() map[string]any {
	e.statsMu.Lock()
	out := map[string]any{"provider": "elevenlabs", "el_agent_id": e.cfg.AgentID, "conversation_id": e.conversationID,
		"emotion_tags": e.emotionTags, "agent_turns": e.agentTurns}
	e.statsMu.Unlock()
	e.fbMu.Lock()
	if e.fallback != nil {
		out["fallback"] = "gemini"
		out["fallback_reason"] = e.fallbackReason
	}
	e.fbMu.Unlock()
	return out
}

func (e *ElevenLabsAgent) Close() {
	if e.closed.Swap(true) {
		return
	}
	e.cancel()
	e.inFlightMu.Lock()
	for id, c := range e.inFlight {
		c()
		delete(e.inFlight, id)
	}
	e.inFlightMu.Unlock()
	e.closeWS("call ended")
	if fb := e.current(); fb != nil {
		fb.Close()
	}
	st := e.VoiceStats()
	e.log.Info("elevenlabs: conversation closed", "conversation_id", st["conversation_id"], "agent_turns", st["agent_turns"],
		"emotion_tags", st["emotion_tags"], "fallback", st["fallback"])
}

// ─────────────────────────── connection ───────────────────────────

func (e *ElevenLabsAgent) signedURL(ctx context.Context) (string, error) {
	u := e.cfg.BaseURL + "/v1/convai/conversation/get-signed-url?agent_id=" + url.QueryEscape(e.cfg.AgentID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("xi-api-key", e.cfg.APIKey)
	resp, err := e.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("signed url request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("signed url: HTTP %d: %.200s", resp.StatusCode, string(body))
	}
	var out struct {
		SignedURL string `json:"signed_url"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.SignedURL == "" {
		return "", fmt.Errorf("signed url: unexpected response")
	}
	return out.SignedURL, nil
}

func (e *ElevenLabsAgent) connect() error {
	if strings.TrimSpace(e.cfg.APIKey) == "" || strings.TrimSpace(e.cfg.AgentID) == "" {
		return errors.New("missing api key or agent id")
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(e.ctx, elevenLabsConnectTimeout)
	defer cancel()
	signed, err := e.signedURL(ctx)
	if err != nil {
		return err
	}
	conn, _, err := websocket.Dial(ctx, signed, nil)
	if err != nil {
		return fmt.Errorf("websocket dial: %w", err)
	}
	conn.SetReadLimit(8 << 20)
	e.wsMu.Lock()
	if e.closed.Load() {
		e.wsMu.Unlock()
		_ = conn.Close(websocket.StatusNormalClosure, "closed")
		return errors.New("agent closed")
	}
	e.ws = conn
	e.wsMu.Unlock()

	vars := map[string]string{}
	for k, v := range e.cfg.DynamicVariables {
		vars[k] = v
	}
	if strings.TrimSpace(vars["first_message"]) == "" {
		vars["first_message"] = "Hello" // same default greeting as Gemini
	}
	e.send(map[string]any{"type": "conversation_initiation_client_data", "dynamic_variables": vars})
	go e.readLoop(conn)

	select {
	case err := <-e.readyCh:
		if err != nil {
			e.closeWS("setup failed")
			return err
		}
	case <-ctx.Done():
		e.closeWS("setup timeout")
		return fmt.Errorf("no conversation metadata within %s", elevenLabsConnectTimeout)
	}
	go e.writeLoop()
	e.log.Info("elevenlabs: conversation started", "setup_ms", time.Since(started).Milliseconds(), "conversation_id", e.conversationIDValue())
	return nil
}

func (e *ElevenLabsAgent) closeWS(reason string) {
	e.wsMu.Lock()
	if e.ws != nil {
		_ = e.ws.Close(websocket.StatusNormalClosure, reason)
		e.ws = nil
	}
	e.wsMu.Unlock()
}

func (e *ElevenLabsAgent) send(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	e.wsMu.Lock()
	defer e.wsMu.Unlock()
	if e.ws == nil || e.closed.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	if err := e.ws.Write(ctx, websocket.MessageText, b); err != nil && e.ctx.Err() == nil {
		e.log.Warn("elevenlabs: write failed", "err", err)
	}
}

func (e *ElevenLabsAgent) conversationIDValue() string {
	e.statsMu.Lock()
	defer e.statsMu.Unlock()
	return e.conversationID
}

// activateFallback hands the call to a Gemini Live agent. Safe to call more than once (only the first one counts).
func (e *ElevenLabsAgent) activateFallback(midCall bool, reason string) error {
	if e.closed.Load() {
		return nil
	}
	e.fbMu.Lock()
	if e.fallback != nil {
		e.fbMu.Unlock()
		return nil
	}
	if e.Fallback == nil {
		e.fbMu.Unlock()
		return errNoFallback
	}
	e.statsMu.Lock()
	transcript := e.transcript.String()
	e.statsMu.Unlock()
	fb := e.Fallback(midCall, transcript)
	if fb == nil {
		e.fbMu.Unlock()
		return errNoFallback
	}
	fb.SetAudioCallbacks(e.FeedAudio, e.OnInterrupt, e.OnTranscript)
	fb.SetEnabled(e.enabled.Load())
	e.fallback = fb
	e.fallbackReason = reason
	e.fbMu.Unlock()

	e.log.Warn("elevenlabs: call continues on the Gemini fallback voice", "reason", reason, "mid_call", midCall)
	e.ready.Store(false)
	e.closeWS("fallback")
	err := fb.Start()
	if e.callActive.Load() {
		fb.TriggerGreeting()
	}
	return err
}

// ─────────────────────────── loops ───────────────────────────

func (e *ElevenLabsAgent) writeLoop() {
	ticker := time.NewTicker(elevenLabsSendEvery)
	defer ticker.Stop()
	silence := base64.StdEncoding.EncodeToString(media.PCMFloat32ToInt16LE(make([]float32, elevenLabsSampleRate*int(elevenLabsSendEvery/time.Millisecond)/1000)))
	var pending []float32
	var lastAudio time.Time
	for {
		select {
		case <-e.ctx.Done():
			return
		case pcm := <-e.audioInCh:
			pending = append(pending, pcm...)
			lastAudio = time.Now()
		case <-ticker.C:
			if e.current() != nil {
				return // the fallback agent has the call now
			}
			if !e.ready.Load() || !e.callActive.Load() || !e.enabled.Load() || e.closed.Load() {
				pending = pending[:0]
				continue
			}
			if len(pending) > 0 {
				e.send(map[string]any{"user_audio_chunk": base64.StdEncoding.EncodeToString(media.PCMFloat32ToInt16LE(pending))})
				pending = pending[:0]
			} else if lastAudio.IsZero() || time.Since(lastAudio) > 2*elevenLabsSendEvery {
				// Keep the stream continuous during caller silence (WhatsApp may stop sending packets), like Gemini.
				e.send(map[string]any{"user_audio_chunk": silence})
			}
		}
	}
}

type elevenLabsMsg struct {
	Type string `json:"type"`
	Meta *struct {
		ConversationID string `json:"conversation_id"`
		Out            string `json:"agent_output_audio_format"`
		In             string `json:"user_input_audio_format"`
	} `json:"conversation_initiation_metadata_event"`
	Audio *struct {
		B64     string `json:"audio_base_64"`
		EventID int64  `json:"event_id"`
	} `json:"audio_event"`
	Interruption *struct {
		EventID int64 `json:"event_id"`
	} `json:"interruption_event"`
	Ping *struct {
		EventID int64 `json:"event_id"`
		PingMs  int   `json:"ping_ms"`
	} `json:"ping_event"`
	User *struct {
		Text string `json:"user_transcript"`
	} `json:"user_transcription_event"`
	Agent *struct {
		Text string `json:"agent_response"`
	} `json:"agent_response_event"`
	Tool *struct {
		Name    string         `json:"tool_name"`
		ID      string         `json:"tool_call_id"`
		Params  map[string]any `json:"parameters"`
		Expects *bool          `json:"expects_response"`
	} `json:"client_tool_call"`
	Error *struct {
		Code    int    `json:"code"`
		Name    string `json:"error_name"`
		Message string `json:"message"`
	} `json:"error_event"`
}

func (e *ElevenLabsAgent) readLoop(conn *websocket.Conn) {
	for {
		_, data, err := conn.Read(e.ctx)
		if err != nil {
			e.onConnectionEnd(err)
			return
		}
		var m elevenLabsMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Type {
		case "conversation_initiation_metadata":
			if m.Meta == nil {
				continue
			}
			if m.Meta.Out != "pcm_16000" || m.Meta.In != "pcm_16000" {
				e.signalReady(fmt.Errorf("unexpected audio formats in=%s out=%s (agent must use pcm_16000)", m.Meta.In, m.Meta.Out))
				return
			}
			e.statsMu.Lock()
			e.conversationID = m.Meta.ConversationID
			e.statsMu.Unlock()
			e.ready.Store(true)
			e.signalReady(nil)
		case "ping":
			if m.Ping != nil {
				e.send(map[string]any{"type": "pong", "event_id": m.Ping.EventID})
			}
		case "audio":
			if m.Audio != nil {
				e.onAudio(m.Audio.B64, m.Audio.EventID)
			}
		case "interruption":
			if m.Interruption != nil {
				e.onInterruption(m.Interruption.EventID)
			}
		case "user_transcript":
			if m.User != nil && strings.TrimSpace(m.User.Text) != "" {
				e.addTranscript("user", m.User.Text)
			}
		case "agent_response":
			if m.Agent != nil {
				text, tags := StripEmotionTags(m.Agent.Text)
				e.statsMu.Lock()
				e.agentTurns++
				e.emotionTags += tags
				e.statsMu.Unlock()
				if text != "" {
					e.addTranscript("assistant", text)
				}
			}
		case "client_tool_call":
			if m.Tool != nil {
				expects := m.Tool.Expects == nil || *m.Tool.Expects
				e.dispatchTool(m.Tool.ID, m.Tool.Name, m.Tool.Params, expects)
			}
		case "client_error":
			if m.Error != nil {
				e.log.Warn("elevenlabs: error event", "code", m.Error.Code, "name", m.Error.Name, "message", m.Error.Message)
			}
		}
	}
}

func (e *ElevenLabsAgent) signalReady(err error) {
	select {
	case e.readyCh <- err:
	default:
	}
}

// onConnectionEnd: the ElevenLabs socket closed. During setup the connect() caller handles it; afterwards the call
// continues on the fallback (mid-call if the caller was already talking).
func (e *ElevenLabsAgent) onConnectionEnd(err error) {
	if e.closed.Load() || e.ctx.Err() != nil || e.current() != nil {
		return
	}
	if !e.ready.Load() {
		e.signalReady(fmt.Errorf("connection closed during setup: %w", err))
		return
	}
	e.ready.Store(false)
	e.log.Warn("elevenlabs: connection lost", "err", err)
	go func() {
		if fbErr := e.activateFallback(e.callActive.Load(), "connection_lost"); fbErr != nil {
			e.log.Error("elevenlabs: connection lost and no fallback available", "err", fbErr)
		}
	}()
}

func (e *ElevenLabsAgent) addTranscript(role, text string) {
	e.statsMu.Lock()
	if e.transcript.Len() < 8000 {
		who := "Caller"
		if role == "assistant" {
			who = "Agent"
		}
		e.transcript.WriteString(who + ": " + strings.TrimSpace(text) + "\n")
	}
	e.statsMu.Unlock()
	if e.OnTranscript != nil {
		e.OnTranscript(TranscriptMessage{Role: role, Text: text, Timestamp: time.Now().UnixMilli()})
	}
}

func (e *ElevenLabsAgent) onAudio(b64 string, eventID int64) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) < 2 {
		return
	}
	pcm := media.PCMInt16LEToFloat32(raw)
	e.outMu.Lock()
	defer e.outMu.Unlock()
	if eventID <= e.lastInterrupt {
		return // audio of a reply the caller interrupted
	}
	out := e.dsp.Process(pcm)
	if !e.enabled.Load() {
		if e.stretch != nil {
			e.stretch.Reset()
		}
		return // a person took over the call
	}
	if e.stretch != nil {
		out = e.stretch.Process(out)
		if e.flushTimer == nil {
			e.flushTimer = time.AfterFunc(elevenLabsFlushAfter, e.flushStretch)
		} else {
			e.flushTimer.Reset(elevenLabsFlushAfter)
		}
	}
	e.playLocked(out)
}

// flushStretch plays the end of a reply that the time stretcher was still holding.
func (e *ElevenLabsAgent) flushStretch() {
	e.outMu.Lock()
	defer e.outMu.Unlock()
	out := e.stretch.Flush()
	if e.closed.Load() || !e.enabled.Load() || e.current() != nil {
		return
	}
	e.playLocked(out)
}

// playLocked sends audio to the caller, or keeps it until the call is answered (outMu held).
func (e *ElevenLabsAgent) playLocked(out []float32) {
	if len(out) == 0 {
		return
	}
	if !e.outputLive {
		e.prewarm = append(e.prewarm, out...) // greeting prepared while ringing
		return
	}
	e.extendPlayLocked(len(out))
	if e.FeedAudio != nil {
		e.FeedAudio(out)
	}
}

func (e *ElevenLabsAgent) onInterruption(eventID int64) {
	e.outMu.Lock()
	if eventID > e.lastInterrupt {
		e.lastInterrupt = eventID
	}
	e.playUntil = time.Now()
	e.dsp.Reset()
	if e.stretch != nil {
		e.stretch.Reset()
	}
	e.outMu.Unlock()
	e.log.Info("elevenlabs: caller interrupted (barge-in)")
	if e.OnInterrupt != nil {
		e.OnInterrupt()
	}
}

// extendPlayLocked advances the playback clock by n samples (outMu held).
func (e *ElevenLabsAgent) extendPlayLocked(n int) {
	now := time.Now()
	if e.playUntil.Before(now) {
		e.playUntil = now
	}
	e.playUntil = e.playUntil.Add(time.Duration(n) * time.Second / elevenLabsSampleRate)
}

func (e *ElevenLabsAgent) dispatchTool(id, name string, params map[string]any, expects bool) {
	tCtx, cancel := context.WithTimeout(e.ctx, elevenLabsToolTimeout)
	e.inFlightMu.Lock()
	e.inFlight[id] = cancel
	e.inFlightMu.Unlock()
	go func() {
		defer func() {
			cancel()
			e.inFlightMu.Lock()
			delete(e.inFlight, id)
			e.inFlightMu.Unlock()
		}()
		var result map[string]any
		isErr := false
		if e.OnToolCall == nil {
			result, isErr = map[string]any{"error": "tool handler not configured"}, true
		} else {
			res, err := e.OnToolCall(tCtx, FunctionCall{ID: id, Name: name, Args: params})
			if errors.Is(tCtx.Err(), context.Canceled) {
				return
			}
			switch {
			case err != nil && errors.Is(tCtx.Err(), context.DeadlineExceeded):
				result, isErr = map[string]any{"error": "timeout"}, true
			case err != nil:
				result, isErr = map[string]any{"error": err.Error()}, true
			case res == nil:
				result = map[string]any{"ok": true}
			default:
				result = res
			}
		}
		if !expects {
			return
		}
		b, err := json.Marshal(result)
		if err != nil {
			b = []byte(`{"error":"unencodable result"}`)
		}
		e.send(map[string]any{"type": "client_tool_result", "tool_call_id": id, "result": string(b), "is_error": isErr})
	}()
}

// ElevenLabsVoiceSpeed reads the optional speed at the end of "elevenlabs:<agent id>:<fallback Gemini voice>:<speed>".
// Missing or invalid means 1 (unchanged).
func ElevenLabsVoiceSpeed(voiceModel string) float64 {
	parts := strings.Split(strings.TrimSpace(voiceModel), ":")
	if len(parts) != 4 || parts[0] != "elevenlabs" {
		return 1
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(parts[3]), 64)
	if err != nil || !(v >= 1) {
		return 1
	}
	return min(v, elevenLabsMaxSpeed)
}

// ParseElevenLabsVoiceModel reads voice_model "elevenlabs:<agent id>:<fallback Gemini voice>[:<speed>]".
func ParseElevenLabsVoiceModel(voiceModel string) (agentID, fallbackVoice string, ok bool) {
	v := strings.TrimSpace(voiceModel)
	if !strings.HasPrefix(v, "elevenlabs:") {
		return "", "", false
	}
	parts := strings.Split(strings.TrimPrefix(v, "elevenlabs:"), ":")
	agentID = strings.TrimSpace(parts[0])
	if agentID == "" {
		return "", "", false
	}
	if len(parts) >= 2 {
		fallbackVoice = strings.TrimSpace(parts[1])
	}
	return agentID, fallbackVoice, true
}
