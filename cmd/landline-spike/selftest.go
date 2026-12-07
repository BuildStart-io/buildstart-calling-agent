package main

import (
	"log/slog"
	"math/rand"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"wacalls/internal/agent"
	"wacalls/internal/landline/audio"
	"wacalls/internal/landline/g711"
	"wacalls/internal/landline/rtc"
)

// runSelfTest checks the landline <-> Gemini audio path without a phone call:
// a "caller" Gemini session speaks a sentence, the audio goes through the landline path
// (16k -> 8k -> A-law -> 8k -> 16k), and is streamed in real time into a receptionist session
// wired exactly like SPIKE_MODE=gemini. It reports whether and when the receptionist answers.
// Usage: landline-spike selftest   (needs GEMINI_API_KEY)
func runSelfTest(log *slog.Logger) int {
	key := os.Getenv("GEMINI_API_KEY")
	if key == "" {
		log.Error("GEMINI_API_KEY required")
		return 2
	}
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	clip := synthCaller(key, quiet, env("SELFTEST_LINE", "Hello, what time do you open tomorrow?"))
	if len(clip) < 2400 {
		log.Error("could not synthesise the caller clip", "samples", len(clip))
		return 1
	}
	log.Info("caller clip ready", "seconds", float64(len(clip))/8000)
	ok := true
	trials := envInt("SELFTEST_TRIALS", 1)
	for _, tail := range splitList(env("SELFTEST_TAILS", "silence,line_noise,line_noise_gated")) {
		answered := 0
		for i := 0; i < trials; i++ {
			res := receptionistTrial(key, quiet, clip, tail)
			log.Info("selftest trial", "tail", tail, "answered", res.answered, "reply_after_ms", res.replyAfterMs,
				"greeting_ms", res.greetingMs, "reply_transcript", res.transcript)
			if res.answered {
				answered++
			}
		}
		log.Info("selftest summary", "tail", tail, "answered", answered, "trials", trials)
		ok = ok && answered == trials
	}
	if !ok {
		return 1
	}
	return 0
}

// synthCaller makes Gemini say one line and returns it as 8 kHz linear PCM after an A-law round trip.
func synthCaller(key string, log *slog.Logger, line string) []int16 {
	var mu sync.Mutex
	var out16 []float32
	last := atomic.Int64{}
	a := agent.NewGeminiLiveAgent(key, env("GEMINI_LIVE_MODEL", ""), "Puck", "You read lines aloud exactly.", line, log)
	a.FeedAudio = func(pcm []float32) {
		mu.Lock()
		out16 = append(out16, pcm...)
		mu.Unlock()
		last.Store(time.Now().UnixNano())
	}
	a.TriggerGreeting()
	defer a.Close()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
		if l := last.Load(); l > 0 && time.Since(time.Unix(0, l)) > 1500*time.Millisecond {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	var down audio.Downsampler
	pcm8 := audio.FloatToInt16(nil, down.Process(nil, out16))
	return g711.PCMA.Decode(nil, g711.PCMA.Encode(nil, pcm8))
}

type trialResult struct {
	answered     bool
	replyAfterMs int64
	greetingMs   int64
	transcript   string
}

func receptionistTrial(key string, log *slog.Logger, clip []int16, tail string) trialResult {
	prompt := env("SPIKE_PROMPT", "You are a friendly receptionist for a test business. Keep answers short. Speak Sinhala unless the caller speaks English.")
	gl := agent.NewGeminiLiveAgent(key, env("GEMINI_LIVE_MODEL", ""), env("SPIKE_VOICE", "Aoede"), prompt,
		env("SPIKE_GREETING", "ආයුබෝවන්! මම ඔබට උදව් කරන්නේ කෙසේද?"), log)
	var mu sync.Mutex
	var firstAudioAfterClip, lastAudio time.Time
	var clipEnd time.Time
	var transcript string
	start := time.Now()
	var greetingDone time.Time
	gl.FeedAudio = func(pcm []float32) {
		now := time.Now()
		mu.Lock()
		lastAudio = now
		if !clipEnd.IsZero() && firstAudioAfterClip.IsZero() && now.After(clipEnd) {
			firstAudioAfterClip = now
		}
		mu.Unlock()
	}
	gl.OnTranscript = func(m agent.TranscriptMessage) {
		mu.Lock()
		if !clipEnd.IsZero() && m.Role == "assistant" {
			transcript += m.Text
		}
		mu.Unlock()
	}
	gl.TriggerGreeting()
	defer gl.Close()

	var up audio.Upsampler
	var gate audio.NoiseGate
	rng := rand.New(rand.NewSource(time.Now().UnixNano()))
	noisy := tail != "silence"
	frame := func(src []int16) {
		f := append([]int16(nil), src...)
		if noisy { // about -50 dBFS hiss under everything, like a quiet PSTN line
			for i := range f {
				f[i] = int16(max(-32768, min(32767, float64(f[i])+rng.NormFloat64()*100)))
			}
		}
		if tail == "line_noise_gated" {
			f = gate.Process(f)
		}
		gl.FeedCallerAudio(up.Process(nil, audio.Int16ToFloat(nil, f)))
	}
	noise := func() []int16 { return make([]int16, rtc.FrameSamples) }
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	// 1) let the greeting play out (caller is quiet), 2) caller speaks, 3) caller waits for 6 s.
	for {
		<-tick.C
		frame(noise())
		mu.Lock()
		quietFor := time.Since(lastAudio)
		hasAudio := !lastAudio.IsZero()
		mu.Unlock()
		if hasAudio && quietFor > 1200*time.Millisecond || time.Since(start) > 15*time.Second {
			break
		}
	}
	greetingDone = time.Now()
	for i := 0; i+rtc.FrameSamples <= len(clip); i += rtc.FrameSamples {
		<-tick.C
		frame(clip[i : i+rtc.FrameSamples])
	}
	mu.Lock()
	clipEnd = time.Now()
	mu.Unlock()
	waitUntil := time.Now().Add(6 * time.Second)
	for time.Now().Before(waitUntil) {
		<-tick.C
		frame(noise())
	}
	mu.Lock()
	defer mu.Unlock()
	r := trialResult{greetingMs: greetingDone.Sub(start).Milliseconds(), transcript: transcript}
	if !firstAudioAfterClip.IsZero() {
		r.answered = true
		r.replyAfterMs = firstAudioAfterClip.Sub(clipEnd).Milliseconds()
	}
	return r
}
