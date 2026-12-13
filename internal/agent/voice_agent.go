package agent

import "time"

// VoiceAgent is what a call needs from the AI voice: Gemini Live (default) or CascadeAgent (local-market agents of the
// global platform, chosen per agent by voice_model "eltts:{…}").
type VoiceAgent interface {
	Start() error
	TriggerGreeting()
	FeedCallerAudio(pcm16 []float32)
	SendSystemCue(text string)
	IsModelSpeaking() bool
	SetEnabled(enabled bool)
	IsEnabled() bool
	HasSpokenWithPeer() bool
	Close()
	// SetAudioCallbacks wires the agent's speech, barge-in and transcripts into the call.
	SetAudioCallbacks(feed func(pcm []float32), onInterrupt func(), onTranscript func(TranscriptMessage))
}

var _ VoiceAgent = (*GeminiLiveAgent)(nil)
var _ VoiceAgent = (*CascadeAgent)(nil)

// SetAudioCallbacks sets FeedAudio, OnInterrupt and OnTranscript (same as assigning the fields directly).
func (g *GeminiLiveAgent) SetAudioCallbacks(feed func(pcm []float32), onInterrupt func(), onTranscript func(TranscriptMessage)) {
	g.FeedAudio = feed
	g.OnInterrupt = onInterrupt
	g.OnTranscript = onTranscript
}

// GoodbyeWait is how long end_call may wait for the agent to finish speaking before hanging up. Gemini keeps its
// original 2.5 s; agents that report a different wait implement goodbyeWaiter.
func GoodbyeWait(v VoiceAgent) time.Duration {
	if w, ok := v.(interface{ GoodbyeWait() time.Duration }); ok {
		return w.GoodbyeWait()
	}
	return 2500 * time.Millisecond
}

// CallVoiceStats returns provider details for the call.completed payload, or nil (Gemini: nothing is added).
func CallVoiceStats(v VoiceAgent) map[string]any {
	if s, ok := v.(interface{ VoiceStats() map[string]any }); ok {
		return s.VoiceStats()
	}
	return nil
}

// DuckLevel is how loud the agent's voice is played: softer while it isn't clear yet whether the caller is talking.
func DuckLevel(on bool) float32 {
	if on {
		return 0.55
	}
	return 1
}
