package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/minio/minio-go/v7"

	"wacalls/internal/agent"
	"wacalls/internal/ambience"
	"wacalls/internal/landline/audio"
	"wacalls/internal/landline/manager"
	"wacalls/internal/landline/pool"
	"wacalls/internal/landline/rtc"
	"wacalls/internal/landline/sip"
)

const (
	landlineMediaTimeout  = 30 * time.Second // no RTP for this long ⇒ BYE (media_lost)
	landlineRingTimeout   = 60 * time.Second // outbound: give up ringing after this
	landlineUnansweredMax = 3 * time.Minute  // D18: blocked inbound calls ring at most this long, then 480
	landlineDefaultMaxSec = 900
)

var landlineCallIDRe = regexp.MustCompile(`^ll_[0-9a-f]{24}$`)

func newLandlineCallID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return "ll_" + hex.EncodeToString(b)
}

// landlineMaxSeconds is the smallest positive cap of: the request, the agent config, the minutes left in the
// account's pool, and the PBX setting max_call_min. Default 15 minutes.
func landlineMaxSeconds(request, agentCfg, remaining, settingsMaxMin int) int {
	best := 0
	for _, v := range []int{request, agentCfg, remaining, settingsMaxMin * 60} {
		if v > 0 && (best == 0 || v < best) {
			best = v
		}
	}
	if best == 0 {
		best = landlineDefaultMaxSec
	}
	return best
}

// landlineDialURI builds the INVITE target for an E.164 Sri Lankan number (platform_settings.landline.dial_format, D21):
// "plus" (default) sip:+94XXXXXXXXX@domain, "plain" sip:94XXXXXXXXX@domain, "national" sip:0XXXXXXXXX@domain.
func landlineDialURI(phone string, s manager.Settings) string {
	user := phone
	switch s.DialFormat {
	case "plain":
		user = strings.TrimPrefix(phone, "+")
	case "national":
		if strings.HasPrefix(phone, "+94") {
			user = "0" + strings.TrimPrefix(phone, "+94")
		}
	}
	return "sip:" + user + "@" + s.SIPDomain
}

type landlineCallOptions struct {
	Greeting       string
	Context        string
	ClientRef      string
	MaxCallSeconds int
}

// landlineCall is one call in progress (for the status endpoint, hang-up and the event payloads).
type landlineCall struct {
	ls          *landlineService
	id          string
	line        manager.Line
	direction   string
	phone       string
	clientRef   string
	sipCallID   atomic.Value
	startedAt   time.Time
	connectedAt atomic.Int64
	log         *slog.Logger

	stopOnce sync.Once
	stop     chan struct{}

	mu          sync.Mutex
	transcripts []CallTranscriptItem
	tools       []ToolInvocationRecord
}

func (ls *landlineService) newCall(line manager.Line, direction, phone, clientRef string) *landlineCall {
	c := &landlineCall{ls: ls, id: newLandlineCallID(), line: line, direction: direction, phone: phone, clientRef: clientRef,
		startedAt: time.Now(), stop: make(chan struct{})}
	c.sipCallID.Store("")
	c.log = ls.log.With("call_id", c.id, "line_id", line.ID, "agent_id", line.AgentID, "direction", direction)
	return c
}

func (c *landlineCall) hangup() { c.stopOnce.Do(func() { close(c.stop) }) }

func (c *landlineCall) view() map[string]any {
	v := map[string]any{"call_id": c.id, "line_id": c.line.ID, "agent_id": c.line.AgentID, "direction": c.direction,
		"phone": c.phone, "started_at": c.startedAt.UnixMilli(), "sip_call_id": c.sipCallID.Load()}
	if t := c.connectedAt.Load(); t > 0 {
		v["connected_at"] = t
	}
	return v
}

// addTranscript merges consecutive fragments of the same speaker (Gemini streams words) into one turn.
func (c *landlineCall) addTranscript(m agent.TranscriptMessage) {
	if strings.TrimSpace(m.Text) == "" || (m.Role != "user" && m.Role != "assistant") {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if n := len(c.transcripts); n > 0 && c.transcripts[n-1].Role == m.Role {
		c.transcripts[n-1].Text += m.Text
		return
	}
	ts := m.Timestamp
	if ts == 0 {
		ts = time.Now().UnixMilli()
	}
	c.transcripts = append(c.transcripts, CallTranscriptItem{Timestamp: ts, Role: m.Role, Text: m.Text})
}

func (c *landlineCall) results() ([]CallTranscriptItem, []ToolInvocationRecord) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tr := make([]CallTranscriptItem, len(c.transcripts))
	for i, t := range c.transcripts {
		t.Text = strings.TrimSpace(t.Text)
		tr[i] = t
	}
	return tr, append([]ToolInvocationRecord{}, c.tools...)
}

func (c *landlineCall) partition() string { return "landline:" + c.line.ID + ":" + c.phone }

func (c *landlineCall) base() map[string]any {
	return map[string]any{
		"call_id": c.id, "caller_number": c.phone, "peer_jid": "", "channel": "landline", "line_id": c.line.ID,
		"sip_call_id": c.sipCallID.Load(), "direction": c.direction,
	}
}

// ─────────────────────────── inbound ───────────────────────────

func (ls *landlineService) onInbound(line manager.Line, settings manager.Settings, sc *sip.Call) {
	phone := pool.NormalizeCaller(sc.Caller)
	c := ls.newCall(line, "inbound", phone, "")
	c.sipCallID.Store(sc.ID)
	c.log.Info("landline incoming call", "sip_call_id", sc.ID)

	if !line.Accepting || line.AgentID == "" || !line.InboundEnabled {
		reason := line.BlockedReason
		if reason == "" {
			reason = "agent_offline"
		}
		ls.ringUnanswered(c, sc, reason)
		return
	}
	cfg, err := ls.agentConfig(context.Background(), line.AgentID)
	if err != nil || !cfg.VoiceEnabled || geminiAPIKeyForPlatform("global") == "" {
		c.log.Warn("landline agent not ready; ringing only", "config_err", err, "voice_enabled", cfg.VoiceEnabled)
		ls.ringUnanswered(c, sc, "agent_offline")
		return
	}
	release, why := ls.cap.Acquire(line.ID, line.MaxCalls)
	if release == nil { // D25: the line is full ⇒ normal busy tone
		c.log.Info("landline line full; 486 Busy Here", "why", why, "max_calls", line.MaxCalls)
		sc.Reject(486, "Busy Here")
		ls.emitMissed(c, "line_busy")
		return
	}
	defer release()
	ls.track(c) // visible and can be hung up while it rings
	defer ls.untrack(c.id)
	sc.Ringing()
	if !c.ring(sc, ls.ringTime()) {
		ls.emitMissed(c, "caller_hung_up")
		return
	}
	media, err := ls.mediaEngine(settings)
	if err != nil {
		c.log.Error("landline media engine", "err", err)
		sc.Reject(500, "Server Internal Error")
		ls.emitMissed(c, "media_failed")
		return
	}
	actx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	peer, answer, err := media.Answer(actx, sc.RemoteSDP)
	cancel()
	if err != nil {
		c.log.Error("landline media answer failed", "err", err)
		sc.Reject(488, "Not Acceptable Here")
		ls.emitMissed(c, "media_failed")
		return
	}
	maxSec := landlineMaxSeconds(0, cfg.MaxCallSeconds, line.MaxCallSeconds, settings.MaxCallMin)
	gl := c.buildAgent(cfg, landlineCallOptions{}, maxSec)
	go func() { // pre-warm Gemini while the 180 Ringing goes out
		if err := gl.Start(); err != nil {
			c.log.Error("landline gemini start", "err", err)
		}
	}()
	ls.runCall(c, sc, peer, gl, maxSec, func() error { return sc.Answer(context.Background(), answer) })
}

// ring lets an incoming call ring for d before it is answered. Audio is set up only afterwards, so answering works the same however
// long it rang. False: the caller hung up (or the call was ended here) first.
func (c *landlineCall) ring(sc *sip.Call, d time.Duration) bool {
	c.log.Info("landline ringing before answering", "ring_ms", d.Milliseconds())
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-sc.Done():
	case <-c.stop:
		sc.Reject(480, "Temporarily Unavailable")
	}
	c.log.Info("landline call ended while ringing", "end_reason", sc.EndReason())
	return false
}

// ringUnanswered implements D18: send 180 Ringing and never answer. The caller hears ringing until they hang up
// (CANCEL ⇒ 487) or the PBX gives up; after landlineUnansweredMax the engine answers 480 itself.
func (ls *landlineService) ringUnanswered(c *landlineCall, sc *sip.Call, reason string) {
	c.log.Info("landline call not accepted; ringing only (D18)", "reason", reason)
	sc.Ringing()
	t := time.NewTimer(landlineUnansweredMax)
	defer t.Stop()
	select {
	case <-sc.Done():
	case <-t.C:
		sc.Reject(480, "Temporarily Unavailable")
	}
	ls.emitMissed(c, reason)
}

func (ls *landlineService) emitMissed(c *landlineCall, reason string) {
	if c.line.AgentID == "" {
		return
	}
	d := c.base()
	d["reason"] = reason
	d["auto_callback_scheduled"] = false
	d["started_at"] = c.startedAt.UnixMilli()
	ls.emit(c.line.AgentID, c.line.ID, c.partition(), "call.missed", d)
}

// ─────────────────────────── outbound ───────────────────────────

var errLandlineNotAccepting = errors.New("landline line is not accepting calls")

// dial reserves a slot and places the call in the background. It returns the call id at once (like the WhatsApp
// /calls endpoint); the result arrives as call.completed or call.ended.
func (ls *landlineService) dial(line manager.Line, settings manager.Settings, ua *sip.UA, phone string, opts landlineCallOptions) (string, string, error) {
	if !line.Accepting || !line.OutboundEnabled {
		return "", "", errLandlineNotAccepting
	}
	cfg, err := ls.agentConfig(context.Background(), line.AgentID)
	if err != nil {
		return "", "agent_config_missing", errLandlineNotAccepting
	}
	if !cfg.VoiceEnabled || geminiAPIKeyForPlatform("global") == "" {
		return "", "agent_offline", errLandlineNotAccepting
	}
	release, why := ls.cap.Acquire(line.ID, line.MaxCalls)
	if release == nil {
		return "", why, errLandlineBusy
	}
	c := ls.newCall(line, "outbound", phone, opts.ClientRef)
	go func() {
		defer release()
		defer func() {
			if r := recover(); r != nil {
				c.log.Error("landline outbound panic recovered", "panic", fmt.Sprint(r))
			}
		}()
		ls.placeCall(c, cfg, settings, ua, opts)
	}()
	return c.id, "", nil
}

var errLandlineBusy = errors.New("landline line busy")

func (ls *landlineService) placeCall(c *landlineCall, cfg AgentConfigRow, settings manager.Settings, ua *sip.UA, opts landlineCallOptions) {
	ls.track(c)
	defer ls.untrack(c.id)
	fail := func(outcome string) {
		d := c.base()
		d["outcome"] = "unanswered"
		d["duration_seconds"] = 0
		d["end_reason"] = outcome
		d["started_at"] = c.startedAt.UnixMilli()
		d["ended_at"] = time.Now().UnixMilli()
		if c.clientRef != "" {
			d["client_ref"] = c.clientRef
		}
		c.log.Info("landline outbound call not connected", "outcome", outcome)
		ls.emit(c.line.AgentID, c.line.ID, c.partition(), "call.ended", d)
	}
	media, err := ls.mediaEngine(settings)
	if err != nil {
		c.log.Error("landline media engine", "err", err)
		fail("failed")
		return
	}
	octx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	peer, offer, err := media.Offer(octx)
	cancel()
	if err != nil {
		c.log.Error("landline media offer failed", "err", err)
		fail("failed")
		return
	}
	maxSec := landlineMaxSeconds(opts.MaxCallSeconds, cfg.MaxCallSeconds, c.line.MaxCallSeconds, settings.MaxCallMin)
	gl := c.buildAgent(cfg, opts, maxSec)
	go func() { // pre-warm while it rings
		if err := gl.Start(); err != nil {
			c.log.Error("landline gemini start", "err", err)
		}
	}()
	ictx, icancel := context.WithTimeout(context.Background(), landlineRingTimeout)
	go func() { // a hang-up request while ringing cancels the INVITE
		select {
		case <-c.stop:
			icancel()
		case <-ictx.Done():
		}
	}()
	sc, err := ua.Invite(ictx, landlineDialURI(c.phone, settings), offer, func(code int) { c.log.Info("landline progress", "code", code) })
	ringTimedOut := errors.Is(ictx.Err(), context.DeadlineExceeded)
	icancel()
	if err != nil {
		peer.Close()
		gl.Close()
		outcome := "failed"
		var es *sip.ErrStatus
		switch {
		case errors.As(err, &es):
			outcome = pool.OutcomeForSIP(es.Code)
		case ringTimedOut:
			outcome = "no_answer"
		}
		c.log.Info("landline invite failed", "err", err)
		fail(outcome)
		return
	}
	c.sipCallID.Store(sc.ID)
	ls.runCall(c, sc, peer, gl, maxSec, func() error { return peer.SetAnswer(sc.RemoteSDP) })
}

// ─────────────────────────── shared call pipeline ───────────────────────────

// landlinePrompt mirrors the global live-call context block (buildCallPrompt in session.go, not shared on purpose: D28).
func landlinePrompt(cfg AgentConfigRow, phone, direction, callContext string) string {
	return landlineContext(cfg, phone, direction, callContext) + cfg.BusinessPrompt
}

// landlineContext is the [LIVE CALL CONTEXT] block of landlinePrompt (the local voice receives it separately).
func landlineContext(cfg AgentConfigRow, phone, direction, callContext string) string {
	tzName := strings.TrimSpace(cfg.Timezone)
	if tzName == "" {
		tzName = "Asia/Colombo"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		loc, tzName = time.UTC, "UTC"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[LIVE CALL CONTEXT]\nCurrent local time: %s (%s)\nTimezone: %s\nChannel: landline telephone call (narrowband audio)\nDirection: %s\nCustomer phone: %s\n",
		time.Now().In(loc).Format("Monday, 2006-01-02 15:04:05 -07:00"), tzName, tzName, direction, phone)
	if ctxTrim := strings.TrimSpace(callContext); ctxTrim != "" {
		b.WriteString("Call purpose / campaign context: ")
		b.WriteString(ctxTrim)
		b.WriteByte('\n')
	}
	b.WriteString("[END LIVE CALL CONTEXT]\n\n")
	return b.String()
}

func (c *landlineCall) buildAgent(cfg AgentConfigRow, opts landlineCallOptions, maxSec int) agent.VoiceAgent {
	greeting := cfg.GreetingMessage
	if g := strings.TrimSpace(opts.Greeting); g != "" {
		greeting = g
	}
	// Local-market agents use the local voice (voice_model "eltts:{…}", see agent.CascadeAgent).
	voice := strings.TrimSpace(cfg.VoiceModel)
	localVoice, useLocalVoice := agent.ParseCascadeVoiceModel(cfg.VoiceModel)
	if fb, isLocal := agent.CascadeFallbackVoice(cfg.VoiceModel); isLocal {
		voice = fb
	}
	if voice == "" || strings.HasPrefix(voice, "dialog-") || strings.HasPrefix(voice, "piper-") || strings.HasPrefix(voice, "models/") {
		voice = "Aoede"
	}
	model := strings.TrimSpace(os.Getenv("GEMINI_LIVE_MODEL"))
	if model == "" {
		model = "models/gemini-3.1-flash-live-preview"
	}
	prompt := landlinePrompt(cfg, c.phone, c.direction, opts.Context)

	var tools []agent.ToolDeclaration
	toolsOK := false
	if len(cfg.ToolsJSON) > 0 && string(cfg.ToolsJSON) != "null" {
		if err := json.Unmarshal(cfg.ToolsJSON, &tools); err != nil {
			c.log.Warn("landline: bad tools_json", "err", err)
		} else if len(tools) > 0 {
			toolsOK = true
		}
	}
	var va agent.VoiceAgent // set below, before any tool call can arrive
	onToolCall := func(ctx context.Context, fc agent.FunctionCall) (map[string]any, error) {
		start := time.Now()
		var res map[string]any
		var err error
		if fc.Name == "end_call" {
			res = map[string]any{"status": "ending_call"}
			go func() { // let the goodbye finish, then hang up
				deadline := time.Now().Add(agent.GoodbyeWait(va))
				time.Sleep(400 * time.Millisecond)
				for time.Now().Before(deadline) && va.IsModelSpeaking() {
					time.Sleep(100 * time.Millisecond)
				}
				time.Sleep(600 * time.Millisecond) // audio still queued in the playout buffer
				c.hangup()
			}()
		} else {
			res, err = c.ls.invokeTool(ctx, c, fc.ID, fc.Name, fc.Args)
		}
		rec := ToolInvocationRecord{Name: fc.Name, Args: fc.Args, Result: res, DurationMs: time.Since(start).Milliseconds()}
		if err != nil {
			rec.Error = err.Error()
		}
		c.mu.Lock()
		c.tools = append(c.tools, rec)
		c.mu.Unlock()
		return res, err
	}
	newGemini := func(greet, promptText string) *agent.GeminiLiveAgent {
		gl := agent.NewGeminiLiveAgent(geminiAPIKeyForPlatform("global"), model, voice, promptText, greet, c.log)
		if toolsOK {
			gl.SetTools(tools)
			gl.OnToolCall = onToolCall
		}
		return gl
	}

	elKey, orKey, sttKey, keysOK := localVoiceKeys()
	if useLocalVoice && !keysOK {
		c.log.Warn("landline agent uses the local voice but ELEVENLABS_API_KEY, OPENROUTER_API_KEY or GEMINI_TRANSCRIBE_API_KEY is not set; using the Gemini fallback voice")
		useLocalVoice = false
	}
	if useLocalVoice {
		o := agent.CascadeOptions{
			Config: localVoice, ElevenLabsKey: elKey, OpenRouterKey: orKey, STTKey: sttKey, Providers: voiceProviders,
			Prompt: cfg.BusinessPrompt, CallContext: landlineContext(cfg, c.phone, c.direction, opts.Context),
			Greeting: greeting, DeferStart: c.direction != "inbound",
		}
		if toolsOK {
			o.Tools = tools
		}
		ea := agent.NewCascadeAgent(o, c.log)
		ea.OnToolCall = onToolCall
		ea.Fallback = func(midCall bool, transcript string) agent.VoiceAgent {
			if midCall {
				return newGemini(midCallApology(greeting), prompt+midCallContext(transcript))
			}
			return newGemini(greeting, prompt)
		}
		va = ea
		return va
	}
	va = newGemini(greeting, prompt)
	return va
}

// invokeTool is the landline copy of Session.invokePlatformTool (same tool.invoke contract on the global tools URL).
func (ls *landlineService) invokeTool(ctx context.Context, c *landlineCall, invocationID, name string, args map[string]any) (map[string]any, error) {
	toolsURL, secret := platformToolsURL("global")
	if toolsURL == "" {
		return nil, fmt.Errorf("platform tools URL not configured")
	}
	data := map[string]any{"invocation_id": invocationID, "call_id": c.id, "caller_number": c.phone, "peer_jid": "",
		"name": name, "args": args, "channel": "landline"}
	if c.clientRef != "" {
		data["client_ref"] = c.clientRef
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(GlobalWebhookEnvelope{EventID: newEventID(), Event: "tool.invoke", OccurredAt: time.Now().UTC().Format(time.RFC3339),
		Platform: "global", SessionID: "landline:" + c.line.ID, BusinessID: c.line.AgentID, Data: raw})
	if err != nil {
		return nil, err
	}
	tctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, toolsURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		req.Header.Set("X-Engine-Signature", signEngineWebhook(secret, time.Now().Unix(), body))
	}
	resp, err := ls.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("tool endpoint returned HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		Result any    `json:"result"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, fmt.Errorf("invalid tool response json: %w", err)
	}
	if parsed.Error != "" {
		return map[string]any{"error": parsed.Error}, nil
	}
	if m, ok := parsed.Result.(map[string]any); ok {
		return m, nil
	}
	return map[string]any{"output": parsed.Result}, nil
}

// lineFrame is the next 20 ms for the phone line. The echo guard hears only the agent's voice: with the office sound in it, it
// would think she never stops talking and mute quiet callers.
func lineFrame(play *audio.Playout, echo *audio.EchoGuard, office *ambience.Bed) []int16 {
	pcm := play.Frame(rtc.FrameSamples)
	f := audio.FloatToInt16(nil, pcm)
	echo.Far(f)
	if office != nil {
		office.Mix(pcm)
		f = audio.FloatToInt16(f[:0], pcm)
	}
	return f
}

// runCall wires audio between the line and Gemini, establishes the call, supervises it and reports the result.
func (ls *landlineService) runCall(c *landlineCall, sc *sip.Call, peer *rtc.Peer, gl agent.VoiceAgent, maxSec int, establish func() error) {
	if c.direction == "inbound" {
		ls.track(c)
		defer ls.untrack(c.id)
	}
	rec := newCallAudioRecorder(c.id, c.line.AgentID, c.log)

	// Gemini (16 kHz) → 8 kHz playout → RTP.
	play := audio.NewPlayout(30)
	var downMu sync.Mutex
	var down audio.Downsampler
	gl.SetAudioCallbacks(func(pcm16k []float32) {
		rec.RecordAgentPCM(pcm16k)
		downMu.Lock()
		out := down.Process(nil, pcm16k)
		downMu.Unlock()
		play.Push(out)
	}, play.Flush, c.addTranscript)
	var office *ambience.Bed
	if ea, ok := gl.(*agent.CascadeAgent); ok {
		ea.OnDuck = func(on bool) { play.Duck(agent.DuckLevel(on)) }
		if ea.OfficeSound() {
			office = ambience.New(8000)
			c.log.Info("office sound", "sound", office.Name)
		}
	}

	// RTP → noise gate → echo guard → 16 kHz → Gemini. The recording keeps the raw line audio.
	var up, upRec audio.Upsampler
	var gate audio.NoiseGate
	var echo audio.EchoGuard
	useGate := !strings.EqualFold(os.Getenv("LANDLINE_NOISE_GATE"), "false")
	useEcho := !strings.EqualFold(os.Getenv("LANDLINE_ECHO_GUARD"), "false")
	peer.SetOnAudio(func(pcm []int16) {
		rec.RecordCallerPCM(upRec.Process(nil, audio.Int16ToFloat(nil, pcm)))
		if useGate {
			pcm = gate.Process(pcm)
		}
		if useEcho {
			pcm = echo.Near(pcm)
		}
		gl.FeedCallerAudio(up.Process(nil, audio.Int16ToFloat(nil, pcm)))
	})
	src := func() []int16 { return lineFrame(play, &echo, office) }
	failed := make(chan string, 1)
	peer.OnFailed = func(reason string) {
		select {
		case failed <- reason:
		default:
		}
	}

	if err := establish(); err != nil {
		c.log.Error("landline call setup failed", "err", err)
		peer.Close()
		gl.Close()
		rec.Stop()
		if c.direction == "inbound" {
			ls.emitMissed(c, "setup_failed")
		} else {
			d := c.base()
			d["outcome"], d["duration_seconds"], d["end_reason"] = "unanswered", 0, "failed"
			d["started_at"], d["ended_at"] = c.startedAt.UnixMilli(), time.Now().UnixMilli()
			if c.clientRef != "" {
				d["client_ref"] = c.clientRef
			}
			ls.emit(c.line.AgentID, c.line.ID, c.partition(), "call.ended", d)
		}
		return
	}
	connected := time.Now()
	c.connectedAt.Store(connected.UnixMilli())
	peer.StartSending(src)
	gl.TriggerGreeting()
	c.log.Info("landline call connected", "max_call_seconds", maxSec)

	var warn *time.Timer
	if maxSec >= 60 {
		warn = time.AfterFunc(time.Duration(maxSec-30)*time.Second, func() {
			gl.SendSystemCue("Polite system reminder: you have about 30 seconds remaining before the maximum call duration limit. Wrap up smoothly and say goodbye.")
		})
	}
	reason := pool.Watch(sc.Done(), sc.EndReason, failed, c.stop, time.Duration(maxSec)*time.Second, landlineMediaTimeout,
		peer.SinceLastRTP, sc.Hangup, time.Second)
	if warn != nil {
		warn.Stop()
	}
	ended := time.Now()
	stats := peer.Stats()
	peer.Close()
	hadConversation := gl.HasSpokenWithPeer()
	voiceStats := agent.CallVoiceStats(gl)
	gl.Close()
	durSec := int(ended.Sub(connected).Seconds())
	transcripts, tools := c.results()
	c.log.Info("landline call ended", "end_reason", reason, "duration_s", durSec, "media_stats", stats, "turns", len(transcripts))

	if stats.PacketsIn > 0 || hadConversation {
		d := c.base()
		d["started_at"], d["connected_at"], d["ended_at"] = c.startedAt.UnixMilli(), connected.UnixMilli(), ended.UnixMilli()
		d["duration_seconds"], d["end_reason"], d["media_stats"] = durSec, reason, stats
		d["transcripts"], d["tool_invocations"] = transcripts, tools
		if c.clientRef != "" {
			d["client_ref"] = c.clientRef
		}
		if voiceStats != nil { // local voice calls only
			d["voice"] = voiceStats
		}
		ls.emit(c.line.AgentID, c.line.ID, c.partition(), "call.completed", d)
		go ls.uploadRecording(c, rec) // queued after call.completed on the same partition, so the row exists
		return
	}
	rec.Stop()
	if c.direction == "inbound" {
		ls.emitMissed(c, "media_failed")
		return
	}
	d := c.base()
	d["outcome"], d["duration_seconds"], d["end_reason"], d["media_stats"] = "unanswered", 0, "media_failed", stats
	d["started_at"], d["ended_at"] = c.startedAt.UnixMilli(), ended.UnixMilli()
	if c.clientRef != "" {
		d["client_ref"] = c.clientRef
	}
	ls.emit(c.line.AgentID, c.line.ID, c.partition(), "call.ended", d)
}

// landlineRecordingPrefix is the "business id" handed to the existing recording helpers, giving object keys
// landline/<agent_id>/<call_id>.wav in the global private bucket (§7.2 item 8).
func landlineRecordingPrefix(agentID string) string { return "landline/" + agentID }

func (ls *landlineService) uploadRecording(c *landlineCall, rec *CallAudioRecorder) {
	defer func() {
		if r := recover(); r != nil {
			c.log.Error("landline recording panic recovered", "panic", fmt.Sprint(r))
		}
	}()
	wav := rec.Stop()
	if len(wav) == 0 {
		return
	}
	client, err := newMinioClientFromEnv()
	if err != nil {
		c.log.Warn("landline recording upload skipped", "reason", err.Error())
		return
	}
	bucket := minioBucketForPlatform("global")
	object := landlineRecordingPrefix(c.line.AgentID) + "/" + c.id + ".wav"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if exists, exErr := client.BucketExists(ctx, bucket); exErr == nil && !exists {
		_ = client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{})
	}
	if _, err := client.PutObject(ctx, bucket, object, bytes.NewReader(wav), int64(len(wav)), minio.PutObjectOptions{ContentType: "audio/wav"}); err != nil {
		c.log.Error("landline recording upload failed", "err", err)
		return
	}
	c.log.Info("landline recording uploaded", "bytes", len(wav))
	ls.emit(c.line.AgentID, c.line.ID, c.partition(), "recording.ready", map[string]any{"call_id": c.id, "recording_key": object, "channel": "landline"})
}
