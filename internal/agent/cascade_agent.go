package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wacalls/internal/voip/media"
)

// CascadeAgent is the voice of local-market agents: Gemini listens (transcribe_live.go), GPT-6 Luna thinks
// (openrouter_stream.go) and ElevenLabs speaks (eleven_tts.go). Turn-taking is our own (turn_detector.go). If one of the
// three can't be used, the call continues on a Gemini Live agent built by Fallback. Global agents never reach this code.
//
// All conversation state belongs to one goroutine (loop). Everything else — callbacks from the call, network answers —
// posts a function to it. Post never blocks, because the call answers and hangs up while holding its media lock. The small
// mutex mu only guards what other goroutines read (playback clock, current line, totals) and is never held while calling out.
type CascadeAgent struct {
	opt CascadeOptions
	cfg CascadeConfig
	log *slog.Logger
	stt sttConfig
	llm llmConfig
	tts ttsConfig

	ctx    context.Context
	cancel context.CancelFunc

	startOnce         sync.Once
	greetingTriggered atomic.Bool
	closed            atomic.Bool
	enabled           atomic.Bool
	callActive        atomic.Bool
	hasSpokenWithPeer atomic.Bool
	replying          atomic.Bool // a reply is being made or played (for end_call's wait)

	postMu sync.Mutex
	posted []func()
	wake   chan struct{}

	audioInCh chan []float32
	lateAudio

	// Loop state.
	in        []float32
	lastAudio time.Time
	frameAt   time.Time
	recent    []float32 // the last moments of caller audio, so the first word isn't lost
	det       *turnDetector
	turn      *callerTurn
	history   callHistory
	reply     *cascadeReply
	spareEar  *ear
	earRetry  time.Time
	spareTTS  *mouth
	ttsRetry  time.Time
	lang      string
	quietFrom time.Time // when the line went quiet
	nudges    int
	waits     int
	helloOver bool // the caller said hello during the greeting; see opening.go
	ending    time.Time
	sttFails  int
	dsp       *media.VoiceMasteringEngine
	stretch   *timeStretcher
	pauses    pauseTamer
	unsure    bool // there is a sound over her voice, and she goes on (softer) until it is known to be the caller talking
	lastFeed  time.Time

	fillerChance int      // percent; see filler.go
	fillersUsed  []string // the last few

	mu        sync.Mutex
	playUntil time.Time
	fillerEnd time.Time // until then a filler sound plays, not the reply
	tail      []float32 // end of what was sent to the caller; its last part may not have been played yet
	levels    []outLevel
	line      *spokenLine
	talk      strings.Builder
	stats     cascadeStats

	fbMu           sync.Mutex
	fallback       VoiceAgent
	fallbackReason string

	FeedAudio    func(pcm []float32)
	OnInterrupt  func()
	OnDuck       func(on bool) // optional: play her voice softer while it isn't clear yet whether the caller is talking
	OnTranscript func(msg TranscriptMessage)
	OnToolCall   func(ctx context.Context, call FunctionCall) (map[string]any, error)
	// Fallback builds a Gemini Live agent when this chain can't be used. midCall reports a failure during the
	// conversation; transcript is what was said so far.
	Fallback func(midCall bool, transcript string) VoiceAgent
}

// CascadeOptions is what one call needs besides the agent's voice configuration.
type CascadeOptions struct {
	Config                               CascadeConfig
	ElevenLabsKey, OpenRouterKey, STTKey string

	Prompt      string // the compiled business prompt, the same for every call so that it stays cached
	CallContext string // the [LIVE CALL CONTEXT] block of this call
	Greeting    string
	Tools       []ToolDeclaration
	// DeferStart prepares nothing until the call is answered (outgoing calls may never be).
	DeferStart bool
	Providers  *Providers // who runs the model; nil is the standard order

	// Tests point these at fake servers.
	ElevenLabsBase, OpenRouterBase, GeminiWSBase, GeminiHTTPBase string
}

const (
	cascadeMaxSpeed     = 1.5
	cascadeToolTimeout  = 10 * time.Second
	cascadeGoodbyeWait  = 8 * time.Second
	cascadeMaxRounds    = 4
	cascadeFlushAfter   = 120 * time.Millisecond
	minQuietFrames      = 120 / frameMs
	cascadePreRoll      = 400 * frameSamples / frameMs
	cascadeSpareRetry   = 2 * time.Second
	cascadeEndingWait   = 15 * time.Second
	cascadeAfterGoodbye = 4 * time.Second // of silence, when the model said goodbye without end_call
	cascadeMaxSTTFails  = 3
	cascadeWaitLonger   = 13 * time.Second // on top of the silence time, when the caller asked to wait
	cascadeMaxWaits     = 8
	cascadeAlmostDone   = 1200 * ttsSampleRate / 1000 // so little was left of a line that "yes" is a reply to it, not listening
	cascadeGoBack       = 4 * time.Second             // how far a paused line may go back to find the start of a phrase
	cascadeVoiceStops   = 500 / frameMs               // frames of a human voice over hers that make her stop
	cascadeSoundStops   = 1200 / frameMs              // and of any other sound (a whisper, a bad line)
	speechRunesPerSec   = 14.0                        // Hasini, before speeding up (measured); used only while a line is still being made
)

var errNoFallback = errors.New("cascade: no fallback configured")

// One client for all calls: the connection to OpenRouter stays open between turns and calls.
var cascadeHTTP = &http.Client{Transport: &http.Transport{
	Proxy: http.ProxyFromEnvironment, ForceAttemptHTTP2: true, MaxIdleConnsPerHost: 20, IdleConnTimeout: 5 * time.Minute,
	TLSHandshakeTimeout: 5 * time.Second, DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
}}

type outLevel struct {
	at  time.Time
	rms float64
}

// spokenLine is the reply being spoken, as far as the caller has heard it (guarded by mu).
type spokenLine struct {
	text    string
	at      time.Time
	fed     int  // samples sent to the caller
	waiting int  // samples ready but not sent
	allMade bool // no more audio will come
	emitted bool
}

type cascadeStats struct {
	turns, interrupted, noise, thrownAway, backupUsed, unheard, resumed, listening, keptOn int
	fillers                                                                                int
	replies, ttsChars                                                                      int
	sttSeconds, sttBackupSeconds                                                           float64
	usage                                                                                  llmUsage
	delays                                                                                 []int
}

// callerTurn is one stretch of caller speech, from the first sound to 600 ms of silence.
type callerTurn struct {
	audio    []float32
	ear      *ear
	attempt  *attempt
	lastLoud time.Time
	overHer  bool // it began while the agent was speaking
	voice    voicedMeter
	line     *spokenLine // what she was saying when it began
	heard    int         // and how much of its audio had been played
}

// attempt is one try at hearing and answering a turn. It starts at the first short pause and is thrown away if the caller
// goes on talking.
type attempt struct {
	cancel    context.CancelFunc
	dropped   bool
	confirmed bool // the caller has really finished
	result    *heard
	reply     *cascadeReply
	lastLoud  time.Time
	overHer   bool
	turn      *callerTurn
	goesOn    bool // the words only show that the caller is listening: she never stopped for them
}

// cascadeReply is one thing the agent says: the greeting, an answer, or a nudge after silence.
type cascadeReply struct {
	ctx    context.Context
	cancel context.CancelFunc

	active    bool // may be heard and may use tools
	hold      bool // paused: the caller started talking; goes on if that was only noise
	done      bool // nothing more will be said
	cut       bool // ended early
	canBeNone bool // saying nothing is a valid answer
	greeting  bool // the first line of the call
	intro     bool // the greeting, or what she adds to it by herself; see opening.go
	ownWords  bool // the model has said something (not only a fixed line)

	rounds     []llmRound
	clean      speechCleaner
	opening    string // first words that may become the recorded sentence, see recorded_line.go
	text       string
	voice      *mouth
	voiceTries int
	spoken     []string // text sent to voice (to repeat it on a new connection)
	open       int      // Finish calls still waiting for their last audio
	thinking   bool
	toolsWait  bool // tools are ready to run once the reply is active
	toolsBusy  bool

	recorded   []float32 // the recorded sentence, not yet allowed out; it comes before held
	held       []float32 // audio not yet allowed out
	unplayed   []float32 // audio taken back at an interruption, already mastered
	again      []float32 // the words just before it, said again when the line goes on
	line       *spokenLine
	heardRunes int
	cacheKey   string
	whole      []float32

	lastLoud                       time.Time
	heardMs, thinkMs               int64
	source                         string
	startedAt, firstWord, firstPCM time.Time
	delayLogged                    bool
	fillers                        []string // sounds that fit before this answer
}

func NewCascadeAgent(o CascadeOptions, log *slog.Logger) *CascadeAgent {
	if log == nil {
		log = slog.Default()
	}
	def := func(p *string, v string) {
		if *p = strings.TrimRight(strings.TrimSpace(*p), "/"); *p == "" {
			*p = v
		}
	}
	def(&o.ElevenLabsBase, elevenLabsBase)
	def(&o.OpenRouterBase, openRouterBase)
	def(&o.GeminiWSBase, geminiWSBase)
	def(&o.GeminiHTTPBase, geminiHTTPBase)
	if strings.TrimSpace(o.Greeting) == "" {
		o.Greeting = "Hello" // same default as Gemini
	}
	o.Config.applyDefaults()
	c := o.Config
	ctx, cancel := context.WithCancel(context.Background())
	a := &CascadeAgent{
		opt: o, cfg: c, log: log.With("component", "cascade"), ctx: ctx, cancel: cancel,
		stt: sttConfig{apiKey: o.STTKey, model: c.STTModel, backup: c.STTBackup, langs: c.STTLangs, vocab: c.Vocabulary,
			backupAfter: time.Duration(c.STTBackupAfter) * time.Millisecond, wsBase: o.GeminiWSBase, httpBase: o.GeminiHTTPBase, http: cascadeHTTP,
			log: newSTTLog(log.With("component", "transcribe"), o.STTKey)},
		llm: llmConfig{apiKey: o.OpenRouterKey, model: c.LLM, spare: c.LLMSpare, effort: c.Thinking, tools: llmTools(o.Tools), base: o.OpenRouterBase, http: cascadeHTTP,
			providers: o.Providers, order: o.Providers.order()},
		tts: ttsConfig{apiKey: o.ElevenLabsKey, voiceID: c.VoiceID, model: c.TTSModel, dict: c.Dictionary, lang: c.Lang,
			stability: c.Stability, similarity: c.Similarity, base: o.ElevenLabsBase},
		wake: make(chan struct{}, 1), audioInCh: make(chan []float32, 200),
		det: newTurnDetector(c), lang: c.Lang, dsp: media.NewVoiceMasteringEngine(ttsSampleRate),
		fillerChance: fillerChance(c.VoiceID),
	}
	if c.Speed > 1 {
		a.stretch = newTimeStretcher(c.Speed)
	}
	a.history.add("system", o.Prompt)
	if s := strings.TrimSpace(o.CallContext + addressNote(o.Greeting)); s != "" {
		a.history.add("user", s)
	}
	a.enabled.Store(true)
	go a.loop()
	return a
}

// ─────────────────────────── VoiceAgent ───────────────────────────

func (a *CascadeAgent) current() VoiceAgent {
	a.fbMu.Lock()
	defer a.fbMu.Unlock()
	return a.fallback
}

func (a *CascadeAgent) Start() error {
	if fb := a.current(); fb != nil {
		return fb.Start()
	}
	if a.opt.DeferStart && !a.greetingTriggered.Load() {
		return nil // prepared in TriggerGreeting, when the call is answered
	}
	a.startOnce.Do(func() { a.post(a.prepare) })
	return nil
}

func (a *CascadeAgent) TriggerGreeting() {
	if a.greetingTriggered.Swap(true) {
		return
	}
	a.callActive.Store(true)
	if fb := a.current(); fb != nil {
		fb.TriggerGreeting()
		return
	}
	a.startOnce.Do(func() { a.post(a.prepare) })
	time.AfterFunc(150*time.Millisecond, func() { a.post(a.answered) }) // same short settle time as the Gemini greeting
}

func (a *CascadeAgent) FeedCallerAudio(pcm16 []float32) {
	if fb := a.current(); fb != nil {
		fb.FeedCallerAudio(pcm16)
		return
	}
	if !a.enabled.Load() || a.closed.Load() || !a.callActive.Load() || len(pcm16) == 0 {
		return
	}
	a.hasSpokenWithPeer.Store(true)
	select {
	case a.audioInCh <- pcm16:
	default: // drop the oldest chunk rather than block the media path
		select {
		case <-a.audioInCh:
		default:
		}
		select {
		case a.audioInCh <- pcm16:
		default:
		}
	}
}

// CallerAudioLate: a piece of the caller's speech is on its way, so the line isn't silent; see late_audio.go.
func (a *CascadeAgent) CallerAudioLate(wait time.Duration) {
	if fb, ok := a.current().(interface{ CallerAudioLate(time.Duration) }); ok {
		fb.CallerAudioLate(wait)
		return
	}
	a.lateAudio.CallerAudioLate(wait)
}

// SendSystemCue gives the agent background information without interrupting it (e.g. the 30-second warning).
func (a *CascadeAgent) SendSystemCue(text string) {
	if fb := a.current(); fb != nil {
		fb.SendSystemCue(text)
		return
	}
	if text != "" {
		a.post(func() { a.history.add("system", text) })
	}
}

// OfficeSound: the owner switched on the soft office sound behind her.
func (a *CascadeAgent) OfficeSound() bool { return a.cfg.OfficeSound }

// IsModelSpeaking is true while the agent's audio is still playing to the caller, or a reply is still being made.
func (a *CascadeAgent) IsModelSpeaking() bool {
	if fb := a.current(); fb != nil {
		return fb.IsModelSpeaking()
	}
	return a.replying.Load() || a.playing()
}

func (a *CascadeAgent) playing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Now().Before(a.playUntil)
}

func (a *CascadeAgent) SetEnabled(enabled bool) {
	a.enabled.Store(enabled)
	if fb := a.current(); fb != nil {
		fb.SetEnabled(enabled)
		return
	}
	if !enabled { // a person took over the call
		a.post(func() {
			a.dropTurn()
			a.stopReply()
			a.quietFrom = time.Time{}
		})
	}
}

func (a *CascadeAgent) IsEnabled() bool {
	if fb := a.current(); fb != nil {
		return fb.IsEnabled()
	}
	return a.enabled.Load()
}

func (a *CascadeAgent) HasSpokenWithPeer() bool {
	if fb := a.current(); fb != nil && fb.HasSpokenWithPeer() {
		return true
	}
	return a.hasSpokenWithPeer.Load()
}

func (a *CascadeAgent) SetAudioCallbacks(feed func(pcm []float32), onInterrupt func(), onTranscript func(TranscriptMessage)) {
	a.FeedAudio = feed
	a.OnInterrupt = onInterrupt
	a.OnTranscript = onTranscript
	if fb := a.current(); fb != nil {
		fb.SetAudioCallbacks(feed, onInterrupt, onTranscript)
	}
}

// GoodbyeWait: audio arrives faster than it plays, so end_call may wait longer for the goodbye to finish.
func (a *CascadeAgent) GoodbyeWait() time.Duration {
	if fb := a.current(); fb != nil {
		return GoodbyeWait(fb)
	}
	return cascadeGoodbyeWait
}

// VoiceStats is added to call.completed (stored with the call: cost, reply delay, backups and fallbacks used).
func (a *CascadeAgent) VoiceStats() map[string]any {
	a.mu.Lock()
	s := a.stats
	delays := append([]int(nil), s.delays...)
	a.mu.Unlock()
	sort.Ints(delays)
	pick := func(p float64) int {
		if len(delays) == 0 {
			return 0
		}
		return delays[min(len(delays)-1, int(p*float64(len(delays))))]
	}
	cached := 0.0
	if s.usage.prompt > 0 {
		cached = math.Round(1000*float64(s.usage.cached)/float64(s.usage.prompt)) / 10
	}
	sttCost := s.sttSeconds/60*0.0064 + s.sttBackupSeconds/60*0.0032
	usd := func(v float64) float64 { return math.Round(v*1e5) / 1e5 }
	out := map[string]any{
		"provider": "gemini-stt+luna+elevenlabs-tts", "llm": a.cfg.LLM, "stt": a.cfg.STTModel, "tts": a.cfg.TTSModel,
		"agent_turns": s.replies, "caller_turns": s.turns, "interrupted": s.interrupted, "resumed": s.resumed, "listening": s.listening, "kept_talking": s.keptOn, "noise_ignored": s.noise, "fillers": s.fillers,
		"early_answers_dropped": s.thrownAway, "stt_backup_used": s.backupUsed, "stt_unheard": s.unheard,
		"tts_chars": s.ttsChars, "stt_seconds": math.Round(s.sttSeconds), "llm_prompt_tokens": s.usage.prompt, "llm_output_tokens": s.usage.output,
		"llm_cached_pct": cached, "reply_ms_p50": pick(.5), "reply_ms_p90": pick(.9),
		"cost_usd": map[string]any{"tts": usd(ttsCost(s.ttsChars)), "stt": usd(sttCost), "llm": usd(s.usage.cost), "total": usd(ttsCost(s.ttsChars) + sttCost + s.usage.cost)},
	}
	a.fbMu.Lock()
	if a.fallback != nil {
		out["fallback"] = "gemini"
		out["fallback_reason"] = a.fallbackReason
	}
	a.fbMu.Unlock()
	return out
}

// Close never waits for the loop: it is called while the call holds its media lock.
func (a *CascadeAgent) Close() {
	if a.closed.Swap(true) {
		return
	}
	a.emitLine()
	a.cancel()
	if fb := a.current(); fb != nil {
		fb.Close()
	}
	a.stt.log.summary()
	st := a.VoiceStats()
	a.log.Info("cascade: conversation closed", "caller_turns", st["caller_turns"], "reply_ms_p50", st["reply_ms_p50"], "reply_ms_p90", st["reply_ms_p90"],
		"interrupted", st["interrupted"], "noise", st["noise_ignored"], "stt_backup", st["stt_backup_used"], "tts_chars", st["tts_chars"],
		"cached_pct", st["llm_cached_pct"], "cost_usd", st["cost_usd"], "fallback", st["fallback"])
}

// ─────────────────────────── loop ───────────────────────────

func (a *CascadeAgent) post(f func()) {
	a.postMu.Lock()
	a.posted = append(a.posted, f)
	a.postMu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *CascadeAgent) loop() {
	tick := time.NewTicker(frameMs * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-a.ctx.Done():
			return
		case <-a.wake:
			a.postMu.Lock()
			todo := a.posted
			a.posted = nil
			a.postMu.Unlock()
			for _, f := range todo {
				if a.ctx.Err() != nil || a.current() != nil {
					return
				}
				f()
			}
		case pcm := <-a.audioInCh:
			a.onCallerAudio(pcm)
		case <-tick.C:
			a.onTick(time.Now())
		}
		if a.current() != nil {
			return // the fallback agent has the call now
		}
		r := a.reply
		a.replying.Store(r != nil && r.active && !r.hold && !r.done && (r.text != "" || r.toolsBusy))
	}
}

// prepare gets everything ready while the phone rings (or when an outgoing call is answered).
func (a *CascadeAgent) prepare() {
	a.refillSpares(time.Now())
	r := a.newReply()
	r.greeting, r.intro = true, true
	r.text = cleanSpeech(a.opt.Greeting)
	r.rounds = []llmRound{{text: r.text}}
	a.reply = r
	a.history.addReply(r)
	r.cacheKey = a.tts.cacheKey(r.text)
	if pcm := recordedGreeting(a.tts.voiceID, a.opt.Greeting); pcm != nil {
		a.log.Info("cascade: recorded line", "sound", "greeting")
		r.recorded = pcm
		r.done = true
	} else if pcm := spokenLines.get(r.cacheKey); pcm != nil {
		r.held = pcm
		r.done = true
	} else {
		a.say(r, r.text)
		a.finishSpeech(r)
	}
	go a.cacheLines(a.tts, linesFor(a.lang))
}

// cacheLines makes the short fixed lines once per voice, so they can be played at once.
func (a *CascadeAgent) cacheLines(c ttsConfig, l fixedLines) {
	for _, text := range []string{l.wait, l.look, l.bye} {
		key := c.cacheKey(text)
		if spokenLines.get(key) != nil {
			continue
		}
		pcm, err := speakLine(a.ctx, c, text)
		if err != nil {
			if a.ctx.Err() == nil {
				a.log.Warn("cascade: fixed line not prepared", "err", redactErr(err))
			}
			return
		}
		a.mu.Lock()
		a.stats.ttsChars += runeCount(text)
		a.mu.Unlock()
		spokenLines.put(key, pcm)
	}
}

func (a *CascadeAgent) answered() {
	if r := a.reply; r != nil && !r.active {
		a.activate(r)
	}
}

func (a *CascadeAgent) onTick(now time.Time) {
	if !a.callActive.Load() || !a.enabled.Load() {
		return
	}
	silence := make([]float32, frameSamples)
	a.lineQuiet(now, func(now time.Time) { a.frame(silence, now) })
	if !a.lastFeed.IsZero() && now.Sub(a.lastFeed) > cascadeFlushAfter {
		a.feedRest()
	}
	a.refillSpares(now)
	a.fillSilence(now)
	a.checkSilence(now)
	if r := a.reply; r != nil && r.done && !r.hold && !a.playing() {
		a.emitLine()
	}
}

// quietGap is how long nothing may arrive before it counts as silence. On an uneven line the caller's speech stops for a
// moment and then comes all at once, and silence put in between broke their words. Until the first short pause (early) nothing
// depends on the silence, and it is counted from its beginning, so waiting this long delays no answer.
func (a *CascadeAgent) quietGap() time.Duration {
	return time.Duration(max(a.det.early-1, minQuietFrames)*frameMs) * time.Millisecond
}

// lineQuiet: the phone sends nothing while the caller is silent, so missing audio counts as silence, unless a piece of the
// caller's speech is known to be on its way.
func (a *CascadeAgent) lineQuiet(now time.Time, silent func(time.Time)) {
	if a.frameAt.IsZero() {
		a.frameAt = now
	}
	if a.lateAudio.waiting(now) {
		a.lastAudio, a.frameAt = now, now
	}
	if now.Sub(a.lastAudio) < a.quietGap() {
		return
	}
	a.in = a.in[:0]
	for ; now.Sub(a.frameAt) >= frameMs*time.Millisecond; a.frameAt = a.frameAt.Add(frameMs * time.Millisecond) {
		if now.Sub(a.frameAt) > time.Second {
			a.frameAt = now.Add(-time.Second)
		}
		silent(now)
	}
}

func (a *CascadeAgent) onCallerAudio(pcm []float32) {
	if !a.enabled.Load() || !a.callActive.Load() {
		return
	}
	now := time.Now()
	a.lastAudio, a.frameAt = now, now
	a.in = append(a.in, pcm...)
	for len(a.in) >= frameSamples {
		a.frame(a.in[:frameSamples:frameSamples], now)
		a.in = a.in[frameSamples:]
	}
	a.in = append([]float32(nil), a.in...)
}

// frame handles 20 ms of caller audio.
func (a *CascadeAgent) frame(pcm []float32, now time.Time) {
	if !a.ending.IsZero() {
		if now.Sub(a.ending) < cascadeEndingWait {
			return // the goodbye is playing and the call is about to end
		}
		a.ending = time.Time{}
	}
	a.recent = append(a.recent, pcm...)
	if n := len(a.recent) - 2*ttsSampleRate; n > 0 {
		a.recent = a.recent[n:]
	}
	speaking, agentLevel := a.agentLevel(now)
	level := frameLevel(pcm)
	ev := a.det.push(level, agentLevel, speaking)
	if t := a.turn; t != nil && ev != turnStart {
		t.audio = append(t.audio, pcm...)
		if t.attempt == nil && ev != turnResume {
			t.ear.Audio(pcm)
		}
		if level >= speechLevel && t.attempt == nil {
			t.lastLoud = now
		}
		t.voice.add(pcm, level >= speechLevel && (!speaking || level >= a.det.relLevel*agentLevel))
		if a.unsure && t.overHer && (t.voice.voiced >= cascadeVoiceStops || t.voice.loud >= cascadeSoundStops) {
			a.stopForCaller()
		}
	}
	switch ev {
	case turnStart:
		a.startTurn(now, speaking)
	case turnEarly:
		a.tryAnswer(now)
	case turnResume:
		a.resumeTurn(now)
	case turnEnd:
		a.endTurn(now)
	}
}

// agentLevel: is the agent being heard right now, and the loudest it was in the last 400 ms.
func (a *CascadeAgent) agentLevel(now time.Time) (bool, float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	from := now.Add(-400 * time.Millisecond)
	drop := 0
	peak := 0.0
	for _, l := range a.levels {
		if l.at.After(now) {
			break
		}
		if l.at.Before(from) {
			drop++
			continue
		}
		peak = max(peak, l.rms)
	}
	a.levels = a.levels[drop:]
	return now.Before(a.playUntil), peak
}

// ─────────────────────────── caller turns ───────────────────────────

func (a *CascadeAgent) startTurn(now time.Time, overAgent bool) {
	n := min(len(a.recent), a.det.length*frameSamples+cascadePreRoll)
	t := &callerTurn{audio: append([]float32(nil), a.recent[len(a.recent)-n:]...), lastLoud: now}
	t.ear = a.takeEar()
	t.ear.Start()
	t.ear.Audio(t.audio)
	for i := max(0, len(t.audio)-a.det.length*frameSamples); i+frameSamples <= len(t.audio); i += frameSamples {
		t.voice.add(t.audio[i:i+frameSamples], frameLevel(t.audio[i:i+frameSamples]) >= speechLevel)
	}
	a.turn = t
	a.nudges, a.waits, a.quietFrom = 0, 0, time.Time{}
	if a.stopFiller(now) {
		overAgent = false
	}
	t.overHer = overAgent || a.unsure || (a.reply != nil && a.reply.hold && len(a.reply.unplayed) > 0)
	if overAgent {
		a.listenOver(t)
	} else if a.reply != nil && !a.reply.done {
		a.reply.hold = true // wait: if this is only noise, the answer goes on
	}
}

// listenOver: there is a sound while she is speaking. She goes on, softer, until it is clear that the caller is talking:
// stopping for every cough and knock broke her sentences in the middle.
func (a *CascadeAgent) listenOver(t *callerTurn) {
	if r := a.reply; r != nil && r.line != nil {
		a.mu.Lock()
		t.line, t.heard = r.line, max(0, r.line.fed-int(max(0, time.Until(a.playUntil))*ttsSampleRate/time.Second))
		a.mu.Unlock()
	}
	a.unsure = true
	a.duck(true)
}

func (a *CascadeAgent) duck(on bool) {
	if a.OnDuck != nil {
		a.OnDuck(on)
	}
}

// stopForCaller: the sound over her voice is the caller talking.
func (a *CascadeAgent) stopForCaller() {
	if !a.unsure {
		return
	}
	if a.playing() {
		a.interrupt()
		return
	}
	a.unsure = false
	a.duck(false)
	if a.reply != nil && !a.reply.done {
		a.reply.hold = true
	}
}

// keepTalking: the sound over her voice was nothing to stop for.
func (a *CascadeAgent) keepTalking() {
	if !a.unsure || a.turn != nil { // another sound has begun: that one decides
		return
	}
	a.unsure = false
	a.duck(false)
	a.mu.Lock()
	a.stats.keptOn++
	a.mu.Unlock()
	if r := a.reply; r != nil && r.hold { // she had just finished a part when another sound came, and the next part waited
		a.release(r)
	} else if r != nil {
		a.runTools(r)
		a.checkDone(r)
	}
}

// tryAnswer runs at the first short pause: ask for the text and start answering, without playing anything yet.
func (a *CascadeAgent) tryAnswer(now time.Time) {
	t := a.turn
	if t == nil {
		return
	}
	t.ear.End()
	ctx, cancel := context.WithCancel(a.ctx)
	at := &attempt{cancel: cancel, lastLoud: t.lastLoud, overHer: t.overHer, turn: t}
	t.attempt = at
	a.det.pending = true
	e, audio, stt := t.ear, append([]float32(nil), t.audio...), a.sttNow()
	a.mu.Lock()
	a.stats.sttSeconds += float64(len(audio)) / ttsSampleRate
	a.mu.Unlock()
	go func() {
		h := hear(ctx, e, audio, stt)
		e.Close()
		a.post(func() { a.onHeard(at, h, len(audio)) })
	}()
}

// resumeTurn: the caller only paused. Throw the early answer away and have the whole turn heard again, so the sentence isn't
// cut in two.
func (a *CascadeAgent) resumeTurn(now time.Time) {
	t := a.turn
	if t == nil {
		return
	}
	if t.attempt != nil {
		t.attempt.drop()
		t.attempt = nil
		a.mu.Lock()
		a.stats.thrownAway++
		a.mu.Unlock()
	}
	t.lastLoud = now
	t.ear = a.takeEar()
	t.ear.Start()
	t.ear.Audio(t.audio)
}

func (at *attempt) drop() {
	at.dropped = true
	at.cancel()
	if at.reply != nil {
		at.reply.cancel()
	}
}

func (a *CascadeAgent) endTurn(now time.Time) {
	t := a.turn
	a.turn = nil
	if t == nil || t.attempt == nil {
		return
	}
	a.quietFrom = now
	t.attempt.confirmed = true
	a.settle(t.attempt)
}

func (a *CascadeAgent) dropTurn() {
	a.det.reset()
	if a.unsure {
		a.unsure = false
		a.duck(false)
	}
	if t := a.turn; t != nil {
		a.turn = nil
		t.ear.Close()
		if t.attempt != nil {
			t.attempt.drop()
		}
	}
}

func (a *CascadeAgent) onHeard(at *attempt, h heard, samples int) {
	if at.dropped {
		return
	}
	if a.turn != nil && a.turn.attempt == at {
		a.det.pending, a.det.goesOn = false, h.err == nil && unfinished(h.text)
	}
	a.mu.Lock()
	if h.source == "backup" {
		a.stats.backupUsed++
		a.stats.sttBackupSeconds += float64(samples) / ttsSampleRate
	}
	a.mu.Unlock()
	if at.overHer && at.turn.voice.voiced < cascadeVoiceStops && errors.Is(h.err, errNothingHeard) {
		a.log.Info("cascade: no words and hardly any voice, but the backup could not confirm it", "err", a.stt.log.why(h.err))
		h = heard{source: h.source, ms: h.ms} // noise
	}
	if h.err != nil {
		a.log.Warn("cascade: turn could not be heard", "err", a.stt.log.why(h.err), "ms", h.ms)
		if a.sttFails++; a.sttFails >= cascadeMaxSTTFails {
			a.fail("transcription_failed")
			return
		}
	} else if h.text != "" {
		a.sttFails = 0
	}
	at.result = &h
	if h.text != "" && a.unsure && at.overHer {
		if at.goesOn = a.goesOnAfter(at); !at.goesOn {
			a.stopForCaller()
		}
	}
	if h.text != "" && !at.goesOn { // start answering now; nothing is heard before the caller has really finished
		r := a.newReply()
		r.lastLoud, r.heardMs, r.source = at.lastLoud, h.ms, h.source
		at.reply = r
		cue := ""
		if at.overHer {
			cue = missedCue(a.notHeard())
		}
		a.think(r, append(a.messagesSoFar(), map[string]any{"role": "user", "content": h.text}), cue)
	}
	a.settle(at)
}

// notHeard is the rest of a paused line that the caller hasn't heard, as far as it is known.
func (a *CascadeAgent) notHeard() string {
	r := a.reply
	if r == nil || r.cut || r.line == nil || !r.hold {
		return ""
	}
	a.mu.Lock()
	n, all := r.line.heard(a.cfg.Speed, 0)
	a.mu.Unlock()
	if all {
		return ""
	}
	_, rest := splitAtWord(r.text, n)
	return rest
}

// goesOnAfter: the caller said something while the agent was speaking, but only to show they are listening, so her line goes on.
func (a *CascadeAgent) goesOnAfter(at *attempt) bool {
	r := a.reply
	if !at.overHer || at.result.err != nil || r == nil || !r.active || !(r.hold || a.unsure) || r.line == nil {
		return false
	}
	hello := a.helloOnly(r, at.result.text)
	if !hello && !justListening(at.result.text) {
		return false
	}
	a.mu.Lock()
	after := 0 // what she has said since the caller began
	if !r.hold && at.turn.line == r.line {
		after = max(0, r.line.fed-at.turn.heard)
	}
	left := after + len(r.unplayed) + len(r.recorded) + len(r.held)
	n, _ := r.line.heard(a.cfg.Speed, after)
	a.mu.Unlock()
	if r.done && left < cascadeAlmostDone && !a.goesOnByItself(r) {
		return false
	}
	return !r.done || hello || !yesWouldAnswer(r.text, n)
}

// messagesSoFar is the conversation for a new answer: a reply that is paused or still playing counts only as far as it was heard.
func (a *CascadeAgent) messagesSoFar() []map[string]any {
	r := a.reply
	if r == nil || r.cut || r.line == nil {
		return a.history.messages()
	}
	a.mu.Lock()
	left := 0
	if d := time.Until(a.playUntil); d > 0 {
		left = int(d * ttsSampleRate / time.Second)
	}
	n, all := r.line.heard(a.cfg.Speed, left)
	a.mu.Unlock()
	if all && r.done {
		return a.history.messages()
	}
	r.cut, r.heardRunes = true, n
	defer func() { r.cut, r.heardRunes = false, 0 }()
	return a.history.messages()
}

// settle acts on a turn once both are known: what the caller said, and that they have finished.
func (a *CascadeAgent) settle(at *attempt) {
	if at.dropped || !at.confirmed || at.result == nil {
		return
	}
	h := at.result
	a.quietFrom = time.Now()
	if at.goesOn { // she didn't stop for it
		a.log.Info("cascade: the caller is only listening, she kept talking")
		a.noteHello()
		a.mu.Lock()
		a.stats.listening++
		a.mu.Unlock()
		a.keepTalking()
		if a.turn == nil && a.reply != nil && a.reply.hold { // stopped by a later sound that has settled already
			a.release(a.reply)
		}
		return
	}
	if h.text != "" && a.goesOnAfter(at) {
		a.log.Info("cascade: the caller is only listening, going on")
		a.noteHello()
		at.drop()
		a.mu.Lock()
		a.stats.listening++
		a.mu.Unlock()
		if a.turn == nil { // otherwise they are talking again, and that decides
			a.release(a.reply)
		}
		return
	}
	a.mu.Lock()
	switch {
	case h.err != nil:
		a.stats.unheard++
	case h.text == "":
		a.stats.noise++
	default:
		a.stats.turns++
	}
	a.mu.Unlock()
	if a.unsure && at.overHer && h.text == "" { // noise that she didn't stop for (if it couldn't be checked, too: it was no clear voice)
		a.log.Info("cascade: sound without words, she kept talking", "ms", h.ms)
		a.keepTalking()
		return
	}
	if h.text == "" && h.err == nil { // noise: carry on as if nothing happened
		a.log.Info("cascade: sound without words ignored", "ms", h.ms)
		if a.reply != nil && a.reply.hold && a.turn == nil {
			a.release(a.reply)
		}
		return
	}
	a.stopReply()
	r := at.reply
	if h.err != nil {
		a.history.add("system", "The caller just said something, but the line was unclear and it could not be understood. Ask them to say it again, in one short sentence.")
		r = a.newReply()
		r.lastLoud = at.lastLoud
		a.think(r, a.history.messages(), "")
	} else {
		a.history.add("user", h.text)
		a.transcript("user", h.text, time.Now())
		if a.history.pastGreeting() {
			r.fillers = fillersFor(h.text)
		}
	}
	a.reply = r
	a.history.addReply(r)
	if a.turn != nil { // already talking again
		r.active, r.hold = true, true
		a.beginLine(r)
		return
	}
	a.activate(r)
}

// ─────────────────────────── replies ───────────────────────────

func (a *CascadeAgent) newReply() *cascadeReply {
	ctx, cancel := context.WithCancel(a.ctx)
	return &cascadeReply{ctx: ctx, cancel: cancel, startedAt: time.Now()}
}

// think asks the model for the next round of a reply. cue is a note for this answer only.
func (a *CascadeAgent) think(r *cascadeReply, messages []map[string]any, cue string) {
	r.thinking = true
	r.rounds = append(r.rounds, llmRound{})
	started := time.Now()
	mayBeEmpty := r.canBeNone || r.ownWords
	llm := a.llm
	llm.stay = looksMisheard(messages)
	a.llm.watched = true // from the second request on: in the first one the provider may not remember the prompt yet
	if cue != "" {
		messages = append(messages, map[string]any{"role": "system", "content": cue})
	}
	go func() {
		res := think(r.ctx, llm, messages, mayBeEmpty, func(s string) {
			a.post(func() {
				if r.ctx.Err() != nil || r.done {
					return
				}
				if r.firstWord.IsZero() {
					r.firstWord, r.thinkMs = time.Now(), time.Since(started).Milliseconds()
				}
				a.onWords(r, r.clean.Push(s))
			})
		})
		a.post(func() { a.onThought(r, res) })
		if res.err == nil && r.ctx.Err() == nil {
			llm.providers.remember(llm, messages)
		}
	}()
}

func (a *CascadeAgent) addWords(r *cascadeReply, words string) {
	if words == "" {
		return
	}
	if r.text != "" && !strings.HasSuffix(r.text, " ") && r.rounds[len(r.rounds)-1].text == "" {
		words = " " + words
	}
	if l := speechLanguage(words); r.voice == nil && l != a.lang && (l == "si" || l == "ta") {
		a.setLanguage(l) // before the voice opens, so this reply is already spoken in the right language
	}
	r.ownWords = true
	r.text += words
	r.rounds[len(r.rounds)-1].text += words
	a.say(r, words)
	a.syncLine(r)
}

func (a *CascadeAgent) onThought(r *cascadeReply, res llmResult) {
	r.thinking = false
	a.log.Info("cascade: thought", "model", res.model, "provider", res.provider, "asked", res.asked, "tries", res.tries, "tools", len(res.calls), "prompt", res.usage.prompt, "cached", res.usage.cached, "dropped", r.ctx.Err() != nil)
	a.mu.Lock()
	a.stats.usage.prompt += res.usage.prompt
	a.stats.usage.cached += res.usage.cached
	a.stats.usage.output += res.usage.output
	a.stats.usage.cost += res.usage.cost
	a.mu.Unlock()
	if r.ctx.Err() != nil || r.done {
		return
	}
	if res.err != nil {
		a.log.Warn("cascade: no answer from the model", "err", res.err)
		if r.text == "" && r.opening == "" {
			a.fail("model_failed")
			return
		}
	}
	a.onWords(r, r.clean.Flush())
	a.noMoreWords(r)
	r.clean = speechCleaner{}
	rd := &r.rounds[len(r.rounds)-1]
	if rd.text != "" {
		a.finishSpeech(r)
	}
	for _, c := range res.calls {
		if c.Name != "" {
			if c.ID == "" {
				c.ID = fmt.Sprintf("call_%d_%d", len(a.history.items), len(rd.calls))
			}
			rd.calls = append(rd.calls, c)
		}
	}
	if len(rd.calls) > 0 {
		r.toolsWait = true
		a.runTools(r)
	}
	a.checkDone(r)
}

// activate lets a reply be heard and use its tools.
func (a *CascadeAgent) activate(r *cascadeReply) {
	r.active, r.hold = true, false
	a.pauses.newLine()
	a.beginLine(r)
	a.release(r)
}

func (a *CascadeAgent) beginLine(r *cascadeReply) {
	a.emitLine() // the previous one
	r.line = &spokenLine{}
	a.mu.Lock()
	a.line = r.line
	a.stats.replies++
	a.mu.Unlock()
	a.syncLine(r)
}

// syncLine updates what Close needs to know about the line being spoken.
func (a *CascadeAgent) syncLine(r *cascadeReply) {
	if r.line == nil {
		return
	}
	a.mu.Lock()
	r.line.text = r.text
	r.line.waiting = len(r.unplayed) + len(r.recorded) + int(float64(len(r.held))/a.cfg.Speed)
	r.line.allMade = r.done
	a.mu.Unlock()
}

// release plays what was waiting and lets the reply go on.
func (a *CascadeAgent) release(r *cascadeReply) {
	if len(r.unplayed) > 0 {
		a.mu.Lock()
		a.stats.resumed++
		a.mu.Unlock()
		a.log.Info("cascade: false interruption, going on", "ms", len(r.unplayed)*1000/ttsSampleRate)
	}
	r.hold = false
	defer func() { r.again = nil }()
	if pcm := r.unplayed; len(pcm) > 0 {
		if back := r.again; len(back) > 0 && r.line != nil {
			a.mu.Lock()
			r.line.fed = max(0, r.line.fed-len(back))
			a.mu.Unlock()
			pcm = append(append([]float32(nil), back...), pcm...)
		}
		r.unplayed = nil
		a.feed(r, pcm)
	}
	a.releaseRecorded(r)
	if pcm := r.held; len(pcm) > 0 {
		r.held = nil
		a.play(r, pcm)
	}
	a.syncLine(r)
	a.runTools(r)
	a.checkDone(r)
}

// interrupt stops the agent at once. The reply is only paused: if the caller's sound has no words, it goes on.
func (a *CascadeAgent) interrupt() {
	r := a.reply
	now := time.Now()
	a.mu.Lock()
	left := 0
	from := now
	if a.fillerEnd.After(now) { // the reply only starts after it
		from = a.fillerEnd
	}
	if a.playUntil.After(from) {
		left = min(len(a.tail), int(a.playUntil.Sub(from)*ttsSampleRate/time.Second))
	}
	rest := append([]float32(nil), a.tail[len(a.tail)-left:]...)
	var again []float32
	if r != nil && r.line != nil {
		r.line.fed -= left
		played := a.tail[:len(a.tail)-left]
		again = lastPhrase(played[max(0, len(played)-r.line.fed):]) // only from this line, not the one before
	}
	a.playUntil, a.fillerEnd, a.tail, a.levels = now, time.Time{}, nil, nil
	a.stats.interrupted++
	a.mu.Unlock()
	rest = append(rest, a.stillInside()...)
	a.lastFeed = time.Time{}
	a.dsp.Reset()
	if r != nil {
		r.hold = true
		r.unplayed, r.again = append(rest, r.unplayed...), again
		a.syncLine(r)
	}
	a.log.Info("cascade: caller interrupted (barge-in)")
	if a.OnInterrupt != nil {
		a.OnInterrupt()
	}
	a.unsure = false
	a.duck(false)
}

// lastPhrase is the end of what was played of a line, from the start of its last phrase on. A line that goes on after an
// interruption starts there, as a person would, and not in the middle of a phrase. A phrase starts after a pause at a comma or
// full stop, or with the line itself; when that is too long ago, after the last short gap between two words.
func lastPhrase(played []float32) []float32 {
	const gapFrames, pauseFrames = 4, 8 // 80 ms, 160 ms
	most := int(cascadeGoBack * ttsSampleRate / time.Second)
	n := min(len(played), most) / frameSamples
	if n == 0 {
		return nil
	}
	from := len(played) - n*frameSamples
	level := make([]float64, n)
	loudest := 0.0
	for i := range level {
		level[i] = frameLevel(played[from+i*frameSamples : from+(i+1)*frameSamples])
		loudest = max(loudest, level[i])
	}
	start, gap := -1, -1
	for i, quiet := n-1, 0; i >= 0 && start < 0; i-- {
		if level[i] > loudest*0.05 {
			quiet = 0
			continue
		}
		quiet++
		at := from + (i+quiet-2)*frameSamples // keep the last 40 ms of the pause
		if quiet == gapFrames && gap < 0 {
			gap = at
		}
		if quiet == pauseFrames {
			start = at
		}
	}
	switch {
	case start >= 0:
	case len(played) <= most:
		start = 0
	case gap >= 0:
		start = gap
	default:
		return nil
	}
	return append([]float32(nil), played[start:]...)
}

// stopReply ends the current reply for good. History keeps only what the caller heard.
func (a *CascadeAgent) stopReply() {
	r := a.reply
	if r == nil {
		return
	}
	a.reply = nil
	if a.playing() {
		a.interrupt()
	} else if a.unsure {
		a.unsure = false
		a.duck(false)
	}
	if r.line != nil {
		a.mu.Lock()
		n, all := r.line.heard(a.cfg.Speed, 0)
		a.mu.Unlock()
		if !all || !r.done {
			r.cut, r.heardRunes = true, n
		}
	} else {
		r.cut = true
	}
	r.done = true
	r.again = nil
	r.cancel()
	a.emitLine()
}

// heard returns how many characters of the line the caller has heard; left is what is still playing.
func (l *spokenLine) heard(speed float64, left int) (int, bool) {
	total := runeCount(l.text)
	played := max(0, l.fed-left)
	if l.allMade {
		all := l.fed + l.waiting
		if all == 0 || played >= all {
			return total, true
		}
		return total * played / all, false
	}
	return min(total, int(float64(played)/ttsSampleRate*speed*speechRunesPerSec)), false
}

// emitLine reports the agent's line to the call log, as far as it was heard.
func (a *CascadeAgent) emitLine() {
	a.mu.Lock()
	l := a.line
	if l == nil || l.emitted {
		a.mu.Unlock()
		return
	}
	l.emitted = true
	left := 0
	if d := time.Until(a.playUntil); d > 0 {
		left = int(d * ttsSampleRate / time.Second)
	}
	n, all := l.heard(a.cfg.Speed, left)
	text, at := strings.TrimSpace(l.text), l.at
	if !all {
		text = cutAtWord(l.text, n)
	}
	a.mu.Unlock()
	if text != "" {
		if at.IsZero() {
			at = time.Now()
		}
		a.transcript("assistant", text, at)
	}
}

func (a *CascadeAgent) transcript(role, text string, at time.Time) {
	a.mu.Lock()
	if a.talk.Len() < 8000 {
		who := "Caller"
		if role == "assistant" {
			who = "Agent"
		}
		a.talk.WriteString(who + ": " + text + "\n")
	}
	a.mu.Unlock()
	if a.OnTranscript != nil {
		a.OnTranscript(TranscriptMessage{Role: role, Text: text, Timestamp: at.UnixMilli()})
	}
}

// checkDone closes a reply when there is nothing more to make.
func (a *CascadeAgent) checkDone(r *cascadeReply) {
	if r.done || r.thinking || r.toolsWait || r.toolsBusy || r.open > 0 {
		return
	}
	r.done = true
	if r.voice != nil {
		r.voice.Close()
		r.voice = nil
	}
	if l := speechLanguage(r.text); l != "" && l != a.lang && r.active && r.ownWords && runeCount(r.text) > 12 {
		a.setLanguage(l)
	}
	if r.canBeNone && r.active && r.text == "" { // the caller asked for a moment: wait longer, and don't count it
		a.nudges--
		a.waits++
		a.syncLine(r)
		a.quietFrom = time.Now().Add(cascadeWaitLonger)
		return
	}
	a.syncLine(r)
	if a.reply == r && r.active {
		a.quietFrom = time.Now()
	}
}

func (a *CascadeAgent) setLanguage(l string) {
	a.log.Info("cascade: language", "from", a.lang, "to", l)
	a.lang = l
	go a.cacheLines(a.ttsNow(), linesFor(l))
}

// ─────────────────────────── tools ───────────────────────────

func (a *CascadeAgent) runTools(r *cascadeReply) {
	if !r.toolsWait || !r.active || r.hold || r.done || a.unsure {
		return
	}
	r.toolsWait, r.toolsBusy = false, true
	i := len(r.rounds) - 1
	rd := &r.rounds[i]
	rd.ran, rd.results = true, make([]string, len(rd.calls))
	calls := append([]llmCall(nil), rd.calls...)
	onlyRecords, ends, looks := true, false, false
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		onlyRecords = onlyRecords && recordOnlyTools[c.Name]
		ends = ends || c.Name == "end_call"
		looks = looks || lookupTools[c.Name]
		names = append(names, c.Name)
	}
	spoken := strings.TrimSpace(rd.text) != ""
	a.log.Info("cascade: tools", "names", strings.Join(names, ","), "with_words", spoken)
	lines := linesFor(a.lang)
	switch {
	case ends && !r.ownWords:
		a.sayFixed(r, lines.bye)
	case !spoken && strings.TrimSpace(r.text) == "" && looks:
		a.sayFixed(r, lines.look)
	case !spoken && strings.TrimSpace(r.text) == "":
		a.sayFixed(r, lines.wait)
	}
	// The reply is complete when the agent has spoken and the tools only save something; their results are kept for later.
	goOn := !ends && !(spoken && onlyRecords) && len(r.rounds) < cascadeMaxRounds
	if ends {
		a.ending = time.Now()
	}
	go func() {
		results := make([]string, len(calls))
		run := func(k int) { results[k] = a.callTool(calls[k]) }
		var wg sync.WaitGroup
		for k, c := range calls {
			if c.Name == "end_call" {
				continue
			}
			wg.Add(1)
			go func() { defer wg.Done(); run(k) }()
		}
		wg.Wait()
		for k, c := range calls { // always last: it hangs up
			if c.Name == "end_call" {
				run(k)
			}
		}
		a.post(func() {
			copy(r.rounds[i].results, results)
			r.toolsBusy = false
			if goOn && r.ctx.Err() == nil && !r.done {
				a.think(r, a.history.messages(), "")
				return
			}
			a.checkDone(r)
		})
	}()
}

// callTool runs a tool to the end even if the caller interrupts: it may have saved something.
func (a *CascadeAgent) callTool(c llmCall) string {
	if a.OnToolCall == nil {
		return `{"error":"tool handler not configured"}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), cascadeToolTimeout) // also finishes if the caller hangs up now
	defer cancel()
	args := toolArgs(c.Args)
	delete(args, sayField)
	res, err := a.OnToolCall(ctx, FunctionCall{ID: c.ID, Name: c.Name, Args: args})
	switch {
	case err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		res = map[string]any{"error": "timeout"}
	case err != nil:
		res = map[string]any{"error": err.Error()}
	case res == nil:
		res = map[string]any{"ok": true}
	}
	b, err := json.Marshal(res)
	if err != nil {
		return `{"error":"unencodable result"}`
	}
	return string(b)
}

// sayFixed says one of the short fixed lines, at once if it has been made before.
func (a *CascadeAgent) sayFixed(r *cascadeReply, text string) {
	if r.text != "" {
		r.text += " "
	}
	r.text += text
	r.rounds[len(r.rounds)-1].text = text
	if pcm := spokenLines.get(a.ttsNow().cacheKey(text)); pcm != nil {
		a.syncLine(r)
		a.onVoice(r, pcm)
		return
	}
	a.say(r, text)
	a.finishSpeech(r)
	a.syncLine(r)
}

// ─────────────────────────── voice ───────────────────────────

func (a *CascadeAgent) ttsNow() ttsConfig {
	c := a.tts
	c.lang = a.lang
	return c
}

// sttNow: callers who speak Tamil are heard clearly better with Tamil alone. The agent's own last reply decides.
func (a *CascadeAgent) sttNow() sttConfig {
	c := a.stt
	if a.lang == "ta" {
		c.langs = []string{"ta-IN"}
	}
	return c
}

func (a *CascadeAgent) say(r *cascadeReply, text string) {
	if r.voice == nil {
		a.openVoice(r)
	}
	r.spoken = append(r.spoken, text)
	r.voice.Say(text)
	a.mu.Lock()
	a.stats.ttsChars += runeCount(text)
	a.mu.Unlock()
}

const speechEnd = "\x00"

func (a *CascadeAgent) finishSpeech(r *cascadeReply) {
	if r.voice == nil {
		return
	}
	r.open++
	r.spoken = append(r.spoken, speechEnd)
	r.voice.Finish()
}

func (a *CascadeAgent) openVoice(r *cascadeReply) {
	m := a.takeMouth()
	r.voice = m
	m.sink.Store(&mouthSink{
		audio: func(pcm []float32) { a.post(func() { a.onReplyAudio(r, m, pcm) }) },
		turnDone: func() {
			a.post(func() {
				if r.voice != m || r.open == 0 {
					return
				}
				if r.open--; r.open == 0 && r.cacheKey != "" && len(r.whole) > 0 {
					spokenLines.put(r.cacheKey, r.whole)
				}
				a.checkDone(r)
			})
		},
	})
	go func() {
		select {
		case <-m.link.dead:
			a.post(func() { a.onVoiceLost(r, m) })
		case <-r.ctx.Done():
			m.Close()
		}
	}()
}

// onVoiceLost: the connection closed before the reply was complete. Say it again on a new one if nothing was heard yet.
func (a *CascadeAgent) onVoiceLost(r *cascadeReply, m *mouth) {
	if r.voice != m || r.done || r.ctx.Err() != nil {
		return
	}
	a.log.Warn("cascade: voice connection lost", "err", redactErr(m.link.Err()), "audio_yet", !r.firstPCM.IsZero())
	r.voice = nil
	if !r.firstPCM.IsZero() { // most of it was said; the rest is lost but the call goes on
		r.open = 0
		a.checkDone(r)
		return
	}
	if r.voiceTries++; r.voiceTries > 1 {
		a.fail("voice_failed")
		return
	}
	a.openVoice(r)
	for _, s := range r.spoken {
		if s == speechEnd {
			r.voice.Finish()
		} else {
			r.voice.Say(s)
		}
	}
}

func (a *CascadeAgent) onReplyAudio(r *cascadeReply, m *mouth, pcm []float32) {
	if r.voice != m || r.ctx.Err() != nil || r.done {
		return
	}
	if r.firstPCM.IsZero() {
		r.firstPCM = time.Now()
	}
	if r.cacheKey != "" {
		r.whole = append(r.whole, pcm...)
	}
	a.onVoice(r, pcm)
}

func (a *CascadeAgent) onVoice(r *cascadeReply, pcm []float32) {
	if !r.active || r.hold {
		r.held = append(r.held, pcm...)
		a.syncLine(r)
		return
	}
	a.play(r, pcm)
}

// play shortens the pauses, masters and speeds up a piece of the voice and sends it to the caller.
func (a *CascadeAgent) play(r *cascadeReply, pcm []float32) {
	out := a.dsp.Process(a.pauses.Process(pcm))
	if a.stretch != nil {
		out = a.stretch.Process(out)
	}
	a.lastFeed = time.Now()
	a.feed(r, out)
}

// stillInside is the end of the voice that play is still holding back.
func (a *CascadeAgent) stillInside() []float32 {
	out := a.dsp.Process(a.pauses.Flush())
	if a.stretch != nil {
		out = append(a.stretch.Process(out), a.stretch.Flush()...)
	}
	return out
}

func (a *CascadeAgent) feedRest() {
	a.lastFeed = time.Time{}
	if r := a.reply; r != nil && r.active && !r.hold {
		a.feed(r, a.stillInside())
	}
}

func (a *CascadeAgent) feed(r *cascadeReply, out []float32) {
	if len(out) == 0 || !a.enabled.Load() || a.closed.Load() {
		return
	}
	now := time.Now()
	a.mu.Lock()
	if a.playUntil.Before(now) {
		a.playUntil = now
	}
	for i := 0; i < len(out); i += frameSamples {
		f := out[i:min(len(out), i+frameSamples)]
		a.levels = append(a.levels, outLevel{a.playUntil.Add(time.Duration(i) * time.Second / ttsSampleRate), frameLevel(f)})
	}
	a.playUntil = a.playUntil.Add(time.Duration(len(out)) * time.Second / ttsSampleRate)
	a.tail = append(a.tail, out...)
	if n := len(a.tail) - int(a.playUntil.Sub(now)*ttsSampleRate/time.Second) - frameSamples; n > 8*ttsSampleRate {
		a.tail = append([]float32(nil), a.tail[n-5*ttsSampleRate:]...) // some of what was played: see lastPhrase
	}
	if r.line != nil {
		if r.line.fed == 0 {
			r.line.at = now
		}
		r.line.fed += len(out)
	}
	a.mu.Unlock()
	if !r.delayLogged {
		r.delayLogged = true
		a.logDelay(r, now)
	}
	if a.FeedAudio != nil {
		a.FeedAudio(out)
	}
}

func (a *CascadeAgent) logDelay(r *cascadeReply, now time.Time) {
	if r.lastLoud.IsZero() {
		return
	}
	total := int(now.Sub(r.lastLoud).Milliseconds())
	a.mu.Lock()
	a.stats.delays = append(a.stats.delays, total)
	a.mu.Unlock()
	voice := int64(0)
	if !r.firstWord.IsZero() && !r.firstPCM.IsZero() {
		voice = r.firstPCM.Sub(r.firstWord).Milliseconds()
	}
	a.log.Info("cascade: reply", "delay_ms", total, "heard_ms", r.heardMs, "heard_by", r.source, "think_ms", r.thinkMs, "voice_ms", voice,
		"rounds", len(r.rounds))
}

// ─────────────────────────── spare connections, silence, failure ───────────────────────────

func (a *CascadeAgent) refillSpares(now time.Time) {
	if a.lang == "" {
		a.lang = a.cfg.Lang
	}
	stt := a.sttNow()
	if !a.spareEar.usable(stt.langs) && now.After(a.earRetry) {
		if a.spareEar != nil {
			a.spareEar.Close()
		}
		a.spareEar = openEar(a.ctx, stt)
		a.earRetry = now.Add(cascadeSpareRetry)
	}
	if !a.spareTTS.usable(a.lang) && now.After(a.ttsRetry) {
		if a.spareTTS != nil {
			a.spareTTS.Close()
		}
		a.spareTTS = openMouth(a.ctx, a.ttsNow())
		a.ttsRetry = now.Add(cascadeSpareRetry)
	}
}

func (a *CascadeAgent) takeEar() *ear {
	stt := a.sttNow()
	e := a.spareEar
	if !e.usable(stt.langs) {
		if e != nil {
			e.Close()
		}
		e = openEar(a.ctx, stt)
	}
	a.spareEar = nil
	a.earRetry = time.Time{}
	a.refillSpares(time.Now())
	return e
}

func (a *CascadeAgent) takeMouth() *mouth {
	m := a.spareTTS
	if !m.usable(a.lang) {
		if m != nil {
			m.Close()
		}
		m = openMouth(a.ctx, a.ttsNow())
	}
	a.spareTTS = nil
	a.ttsRetry = time.Time{}
	a.refillSpares(time.Now())
	return m
}

// checkSilence says something when the caller has been quiet for a while after the agent finished.
func (a *CascadeAgent) checkSilence(now time.Time) {
	if a.turn != nil || !a.ending.IsZero() || (a.reply != nil && !a.reply.done) || a.reply == nil || !a.reply.active {
		return
	}
	a.mu.Lock()
	from := a.playUntil
	a.mu.Unlock()
	if a.quietFrom.After(from) {
		from = a.quietFrom
	}
	if from.IsZero() {
		return
	}
	if quiet := now.Sub(from); quiet >= cascadeAfterGoodbye && a.history.callerSpoke() && saidGoodbye(a.reply.text) {
		// Both are finished, but the model didn't use end_call.
		a.log.Info("cascade: goodbye was said, ending the call")
		a.emitLine()
		a.ending = now
		go a.callTool(llmCall{Name: "end_call", Args: "{}"})
		return
	} else if a.goesOnByItself(a.reply) {
		if quiet >= a.openingPause() {
			a.goOnAfterGreeting()
		}
		return
	} else if quiet < time.Duration(a.cfg.TurnTimeoutS)*time.Second {
		return
	}
	a.emitLine()
	a.nudges++
	cue := "The caller has said nothing for a while. If they asked you to wait, answer with nothing at all. Otherwise say one very short sentence to check that they are still there, or help them with your last question. Don't repeat yourself."
	if a.nudges >= 3 || a.waits >= cascadeMaxWaits {
		cue = "The caller has still said nothing. Say a short, polite goodbye and use end_call in the same message."
	}
	a.history.add("system", cue)
	r := a.newReply()
	r.canBeNone = true
	a.reply = r
	a.think(r, a.history.messages(), "")
	a.history.addReply(r)
	a.activate(r)
}

// fail hands the call to the Gemini Live agent.
func (a *CascadeAgent) fail(reason string) {
	if a.closed.Load() || a.current() != nil {
		return
	}
	midCall := a.callActive.Load() && (a.reply == nil || !a.reply.lastLoud.IsZero() || len(a.history.items) > 3)
	if a.Fallback == nil {
		a.log.Error("cascade: cannot go on", "reason", reason, "err", errNoFallback)
		return
	}
	if a.playing() {
		a.interrupt()
	}
	a.emitLine()
	a.mu.Lock()
	talk := a.talk.String()
	a.mu.Unlock()
	fb := a.Fallback(midCall, talk)
	if fb == nil {
		a.log.Error("cascade: cannot go on", "reason", reason, "err", errNoFallback)
		return
	}
	fb.SetAudioCallbacks(a.FeedAudio, a.OnInterrupt, a.OnTranscript)
	fb.SetEnabled(a.enabled.Load())
	a.fbMu.Lock()
	a.fallback, a.fallbackReason = fb, reason
	a.fbMu.Unlock()
	a.replying.Store(false)
	a.log.Warn("cascade: call continues on the Gemini fallback voice", "reason", reason, "mid_call", midCall)
	if a.closed.Load() { // hung up meanwhile
		fb.Close()
		return
	}
	a.dropTurn()
	if a.spareEar != nil {
		a.spareEar.Close()
	}
	if a.spareTTS != nil {
		a.spareTTS.Close()
	}
	if a.reply != nil {
		a.reply.cancel()
	}
	go func() {
		if err := fb.Start(); err != nil {
			a.log.Error("cascade: fallback did not start", "err", err)
		}
		if a.callActive.Load() {
			fb.TriggerGreeting()
		}
	}()
}
