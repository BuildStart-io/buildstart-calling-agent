// landline-spike is the Phase 0 prototype from calling-agent-global/reports/LOCAL_INTEGRATION.md §7 / §13.
// It is a SEPARATE binary (own systemd unit, own port, own test extension) and never runs inside the
// production engine. It registers one Cloud Telecom extension over WSS, answers inbound calls and can
// place one outbound call, with media over Pion (G.711, DTLS-SRTP, ICE) and either a test tone, an echo,
// or the unchanged Gemini Live agent on the other end.
//
// Configuration is read from the environment only (the SIP password is never accepted as a flag and never logged):
//
//	LANDLINE_EXTENSION, LANDLINE_PASSWORD             required
//	LANDLINE_WSS_URL     default wss://pbx01.cloudtelecom.lk:8089/ws
//	LANDLINE_DOMAIN      default pbx01.cloudtelecom.lk
//	LANDLINE_STUN        default stun:stun.l.google.com:19302
//	SPIKE_MODE           tone | echo | gemini (default tone)
//	SPIKE_ACCEPTING      true | false (false = let inbound calls ring unanswered, D18)
//	SPIKE_MAX_CALLS      max simultaneous calls on the line (default 1; extra callers get 486 Busy Here)
//	SPIKE_MAX_CALL_SECONDS  hard cap per call (default 120)
//	SPIKE_UDP_PORT_MIN / SPIKE_UDP_PORT_MAX  Pion UDP range (default 40000-40100)
//	LANDLINE_ICE_INTERFACES  e.g. eth0 (default: all but docker/bridge/veth interfaces)
//	LANDLINE_OFFER_SETUP     active (default) | actpass: DTLS role offered on outbound calls
//	SPIKE_SIP_TRACE      true = log SIP start lines and SDP media lines (never auth headers)
//	SPIKE_HTTP_ADDR      default 127.0.0.1:8099 (GET /status, POST /dial {"phone":"+94XXXXXXXXX"})
//	GEMINI_API_KEY, GEMINI_LIVE_MODEL, SPIKE_VOICE, SPIKE_PROMPT, SPIKE_GREETING   for SPIKE_MODE=gemini
package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pion/webrtc/v4"

	"wacalls/internal/agent"
	"wacalls/internal/landline/audio"
	"wacalls/internal/landline/rtc"
	"wacalls/internal/landline/sip"
)

var slPhone = regexp.MustCompile(`^\+94\d{9}$`)

type spike struct {
	log        *slog.Logger
	ua         *sip.UA
	media      *rtc.Engine
	domain     string
	mode       string
	accepting  bool
	maxCalls   int
	maxSeconds int

	mu     sync.Mutex
	active int

	registered atomic.Bool
	regErr     atomic.Value
	total      atomic.Int64
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(env(k, "")); err == nil {
		return v
	}
	return def
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if len(os.Args) > 1 && os.Args[1] == "selftest" {
		os.Exit(runSelfTest(log))
	}
	ext, pass := env("LANDLINE_EXTENSION", ""), os.Getenv("LANDLINE_PASSWORD")
	if ext == "" || pass == "" {
		log.Error("LANDLINE_EXTENSION and LANDLINE_PASSWORD are required")
		os.Exit(2)
	}
	media, err := rtc.NewEngine(rtc.Config{
		ICEServers: []webrtc.ICEServer{{URLs: []string{env("LANDLINE_STUN", "stun:stun.l.google.com:19302")}}},
		UDPPortMin: uint16(envInt("SPIKE_UDP_PORT_MIN", 40000)),
		UDPPortMax: uint16(envInt("SPIKE_UDP_PORT_MAX", 40100)),
		Interfaces: splitList(env("LANDLINE_ICE_INTERFACES", "")),
		OfferSetup: env("LANDLINE_OFFER_SETUP", "active"),
		Log:        log,
	})
	if err != nil {
		log.Error("media engine", "err", err)
		os.Exit(1)
	}
	s := &spike{
		log: log, media: media, domain: env("LANDLINE_DOMAIN", "pbx01.cloudtelecom.lk"),
		mode: env("SPIKE_MODE", "tone"), accepting: env("SPIKE_ACCEPTING", "true") != "false",
		maxCalls: envInt("SPIKE_MAX_CALLS", 1), maxSeconds: envInt("SPIKE_MAX_CALL_SECONDS", 120),
	}
	if s.mode == "gemini" && os.Getenv("GEMINI_API_KEY") == "" {
		log.Error("SPIKE_MODE=gemini needs GEMINI_API_KEY")
		os.Exit(2)
	}
	sipCfg := sip.Config{
		WSSURL: env("LANDLINE_WSS_URL", "wss://pbx01.cloudtelecom.lk:8089/ws"), Domain: s.domain,
		Extension: ext, Password: pass, Register: true, Log: log,
	}
	if env("SPIKE_SIP_TRACE", "") == "true" {
		sipCfg.Trace = traceSIP(log)
	}
	s.ua = sip.NewUA(sipCfg)
	s.ua.OnRegState = func(st sip.RegState) {
		s.registered.Store(st.Registered)
		if st.Err != nil {
			s.regErr.Store(st.Err.Error())
			log.Warn("registration", "registered", false, "err", st.Err.Error())
		} else {
			s.regErr.Store("")
			log.Info("registration", "registered", st.Registered, "expires", st.Expires)
		}
	}
	s.ua.OnInvite = s.onInvite

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go s.serveHTTP(ctx, env("SPIKE_HTTP_ADDR", "127.0.0.1:8099"))
	log.Info("landline spike starting", "ext", ext, "domain", s.domain, "mode", s.mode, "accepting", s.accepting, "max_calls", s.maxCalls)
	s.ua.Run(ctx)
	log.Info("landline spike stopped")
}

func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// traceSIP logs the start line, CSeq, status and the SDP lines that matter for media (never auth headers).
func traceSIP(log *slog.Logger) func(string, *sip.Message) {
	return func(dir string, m *sip.Message) {
		first := m.Method + " " + m.RequestURI
		if !m.IsRequest() {
			first = strconv.Itoa(m.StatusCode) + " " + m.Reason
		}
		var sdp []string
		for _, ln := range strings.Split(string(m.Body), "\n") {
			ln = strings.TrimSpace(ln)
			if strings.HasPrefix(ln, "c=") || strings.HasPrefix(ln, "m=") || ln == "a=sendrecv" || ln == "a=sendonly" ||
				ln == "a=recvonly" || ln == "a=inactive" || strings.HasPrefix(ln, "a=setup") || strings.HasPrefix(ln, "a=ice-ufrag") {
				sdp = append(sdp, ln)
			}
		}
		log.Info("sip", "dir", dir, "line", first, "cseq", m.Get("CSeq"), "call_id", m.Get("Call-ID"), "sdp", strings.Join(sdp, " | "))
	}
}

func (s *spike) reserve() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active >= s.maxCalls {
		return false
	}
	s.active++
	return true
}

func (s *spike) release() {
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
}

func (s *spike) safe(where string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("spike panic recovered", "where", where, "panic", fmt.Sprint(r), "stack", string(debug.Stack()))
		}
	}()
	fn()
}

func (s *spike) onInvite(c *sip.Call) {
	s.safe("onInvite", func() {
		log := s.log.With("sip_call_id", c.ID, "caller", c.Caller, "direction", "inbound")
		log.Info("incoming call")
		if !s.accepting { // D18: ring, never answer; the PBX CANCELs when the caller hangs up
			c.Ringing()
			<-c.Done()
			log.Info("missed call (not accepting)", "end_reason", c.EndReason())
			return
		}
		if !s.reserve() {
			log.Info("line full; 486 Busy Here", "max_calls", s.maxCalls)
			c.Reject(486, "Busy Here")
			return
		}
		defer s.release()
		c.Ringing()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		peer, answer, err := s.media.Answer(ctx, c.RemoteSDP)
		cancel()
		if err != nil {
			log.Error("media answer failed", "err", err)
			c.Reject(488, "Not Acceptable Here")
			return
		}
		s.runCall(log, c, peer, func() error { return c.Answer(context.Background(), answer) })
	})
}

// runCall wires audio for one established call and blocks until it ends.
func (s *spike) runCall(log *slog.Logger, c *sip.Call, peer *rtc.Peer, establish func() error) {
	s.total.Add(1)
	start := time.Now()
	var gm0 runtime.MemStats
	runtime.ReadMemStats(&gm0)
	g0 := runtime.NumGoroutine()

	failed := make(chan string, 1)
	peer.OnFailed = func(reason string) {
		select {
		case failed <- reason:
		default:
		}
	}
	src, closeSrc := s.wireAudio(log, peer, c.Caller)
	defer closeSrc()
	if err := establish(); err != nil {
		log.Error("call setup failed", "err", err)
		peer.Close()
		return
	}
	peer.StartSending(src)
	log.Info("call connected")

	reason := ""
	maxT := time.NewTimer(time.Duration(s.maxSeconds) * time.Second)
	defer maxT.Stop()
	watch := time.NewTicker(time.Second)
	defer watch.Stop()
loop:
	for {
		select {
		case <-c.Done():
			reason = c.EndReason()
			break loop
		case r := <-failed:
			reason = r
			c.Hangup()
			break loop
		case <-maxT.C:
			reason = "max_duration"
			c.Hangup()
			break loop
		case <-watch.C:
			if peer.SinceLastRTP() > 30*time.Second {
				reason = "media_lost"
				c.Hangup()
				break loop
			}
		}
	}
	st := peer.Stats()
	peer.Close()
	var gm1 runtime.MemStats
	runtime.ReadMemStats(&gm1)
	log.Info("call ended", "end_reason", reason, "duration_s", int(time.Since(start).Seconds()),
		"media_stats", st, "goroutines_delta", runtime.NumGoroutine()-g0, "heap_mb", gm1.HeapAlloc>>20)
}

// wireAudio returns the 20 ms frame source for RTP and connects caller audio according to SPIKE_MODE.
func (s *spike) wireAudio(log *slog.Logger, peer *rtc.Peer, caller string) (func() []int16, func()) {
	switch s.mode {
	case "echo": // caller hears themselves ~200 ms later: proves both media directions by ear
		play := audio.NewPlayout(2)
		peer.SetOnAudio(func(pcm []int16) { play.Push(audio.Int16ToFloat(nil, pcm)) })
		return func() []int16 { return audio.FloatToInt16(nil, play.Frame(rtc.FrameSamples)) }, func() {}
	case "gemini":
		return s.wireGemini(log, peer, caller)
	default: // tone: 440 Hz beeps, 1 s on / 1 s off; logs inbound audio level once per second
		var n int
		var level atomic.Int64
		peer.SetOnAudio(func(pcm []int16) {
			var e float64
			for _, v := range pcm {
				e += float64(v) * float64(v)
			}
			level.Store(int64(math.Sqrt(e / float64(len(pcm)))))
		})
		return func() []int16 {
			out := make([]int16, rtc.FrameSamples)
			for i := range out {
				if (n/8000)%2 == 0 {
					out[i] = int16(6000 * math.Sin(2*math.Pi*440*float64(n)/8000))
				}
				n++
			}
			if n%8000 < rtc.FrameSamples {
				log.Info("inbound audio level", "rms", level.Load())
			}
			return out
		}, func() {}
	}
}

func (s *spike) wireGemini(log *slog.Logger, peer *rtc.Peer, caller string) (func() []int16, func()) {
	prompt := env("SPIKE_PROMPT", "You are a friendly receptionist for a test business. Keep answers short. Speak Sinhala unless the caller speaks English.")
	gl := agent.NewGeminiLiveAgent(os.Getenv("GEMINI_API_KEY"), env("GEMINI_LIVE_MODEL", ""), env("SPIKE_VOICE", "Aoede"),
		prompt+"\nThe caller's number is "+caller+".", env("SPIKE_GREETING", "ආයුබෝවන්! මම ඔබට උදව් කරන්නේ කෙසේද?"), log)
	play := audio.NewPlayout(30)
	var downMu sync.Mutex
	var down audio.Downsampler
	gl.FeedAudio = func(pcm16k []float32) {
		downMu.Lock()
		out := down.Process(nil, pcm16k)
		downMu.Unlock()
		play.Push(out)
	}
	gl.OnInterrupt = play.Flush
	gl.OnTranscript = func(m agent.TranscriptMessage) { log.Info("transcript", "role", m.Role, "text", m.Text) }
	rec := newRecorder(env("SPIKE_RECORD_DIR", ""))
	var up audio.Upsampler // only used from the RTP read goroutine
	var gate audio.NoiseGate
	var echo audio.EchoGuard
	useGate := env("LANDLINE_NOISE_GATE", "true") != "false"
	useEcho := env("LANDLINE_ECHO_GUARD", "true") != "false"
	peer.SetOnAudio(func(pcm []int16) {
		rec.add(0, pcm)
		if useGate {
			pcm = gate.Process(pcm)
		}
		if useEcho {
			pcm = echo.Near(pcm)
		}
		rec.add(1, pcm)
		gl.FeedCallerAudio(up.Process(nil, audio.Int16ToFloat(nil, pcm)))
	})
	go s.safe("geminiStart", func() {
		if err := gl.Start(); err != nil {
			log.Error("gemini start", "err", err)
		}
	})
	gl.TriggerGreeting()
	src := func() []int16 {
		f := audio.FloatToInt16(nil, play.Frame(rtc.FrameSamples))
		echo.Far(f)
		rec.add(2, f)
		return f
	}
	return src, func() {
		gl.Close()
		if path, err := rec.save(); err != nil {
			log.Error("recording not saved", "err", err)
		} else if path != "" {
			log.Info("diagnostic recording saved", "prefix", path)
		}
	}
}

// recorder keeps three 8 kHz tracks aligned to wall-clock time (gaps, e.g. PBX silence suppression,
// are filled with silence): 0 = raw line audio, 1 = what Gemini hears, 2 = what the line receives.
// Disabled unless SPIKE_RECORD_DIR is set. Files are written 0600.
type recorder struct {
	dir     string
	mu      sync.Mutex
	tracks  [3][]int16
	started time.Time
}

var recNames = [3]string{"line-in-raw", "heard-by-gemini", "sent-to-line"}

func newRecorder(dir string) *recorder { return &recorder{dir: dir, started: time.Now()} }

func (r *recorder) add(track int, pcm []int16) {
	if r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t := &r.tracks[track]
	end := int(time.Since(r.started).Seconds()*8000) - len(pcm)
	if end > len(*t) && end-len(*t) < 8000*10 { // pad a gap with silence (bounded)
		*t = append(*t, make([]int16, end-len(*t))...)
	}
	if len(*t) < 8000*300 {
		*t = append(*t, pcm...)
	}
}

func (r *recorder) save() (string, error) {
	if r.dir == "" {
		return "", nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	prefix := filepath.Join(r.dir, r.started.UTC().Format("20060102T150405"))
	for i, name := range recNames {
		if err := writeWAV(prefix+"-"+name+"-8k.wav", 8000, r.tracks[i]); err != nil {
			return "", err
		}
	}
	return prefix, nil
}

func writeWAV(path string, rate int, pcm []int16) error {
	var b bytes.Buffer
	n := len(pcm) * 2
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+n))
	b.WriteString("WAVEfmt ")
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(rate * 2), uint16(2), uint16(16)} {
		_ = binary.Write(&b, binary.LittleEndian, v)
	}
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(n))
	_ = binary.Write(&b, binary.LittleEndian, pcm)
	return os.WriteFile(path, b.Bytes(), 0o600)
}

// dial places one outbound call to a Sri Lankan number.
func (s *spike) dial(phone string) error {
	if !slPhone.MatchString(phone) {
		return fmt.Errorf("only Sri Lankan numbers in +94XXXXXXXXX format")
	}
	if !s.reserve() {
		return fmt.Errorf("line full")
	}
	go s.safe("dial", func() {
		defer s.release()
		log := s.log.With("callee", phone, "direction", "outbound")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		peer, offer, err := s.media.Offer(ctx)
		cancel()
		if err != nil {
			log.Error("media offer failed", "err", err)
			return
		}
		ictx, icancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer icancel()
		c, err := s.ua.Invite(ictx, "sip:"+phone+"@"+s.domain, offer, func(code int) { log.Info("progress", "code", code) })
		if err != nil {
			peer.Close()
			outcome := "failed"
			if es, ok := err.(*sip.ErrStatus); ok {
				switch es.Code {
				case 486, 600:
					outcome = "busy"
				case 408, 480, 487:
					outcome = "no_answer"
				case 404, 484:
					outcome = "invalid_number"
				}
			}
			log.Info("outbound call not connected", "outcome", outcome, "err", err)
			return
		}
		log = log.With("sip_call_id", c.ID)
		s.runCall(log, c, peer, func() error { return peer.SetAnswer(c.RemoteSDP) })
	})
	return nil
}

func (s *spike) serveHTTP(ctx context.Context, addr string) {
	if !strings.HasPrefix(addr, "127.0.0.1:") && !strings.HasPrefix(addr, "localhost:") {
		s.log.Error("SPIKE_HTTP_ADDR must be a loopback address; control API disabled", "addr", addr)
		return
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		active := s.active
		s.mu.Unlock()
		e, _ := s.regErr.Load().(string)
		_ = json.NewEncoder(w).Encode(map[string]any{"registered": s.registered.Load(), "last_error": e, "active_calls": active,
			"total_calls": s.total.Load(), "goroutines": runtime.NumGoroutine(), "mode": s.mode, "accepting": s.accepting})
	})
	mux.HandleFunc("POST /dial", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Phone string `json:"phone"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		if err := s.dial(strings.TrimSpace(body.Phone)); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	})
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		s.log.Error("http", "err", err)
	}
}
