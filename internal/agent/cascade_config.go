package agent

import (
	"encoding/json"
	"strings"
)

// CascadeConfig is everything after "eltts:" in voice_model. Only calling-agent-global writes it, and only for agents of
// local workspaces; every other voice_model keeps using Gemini Live.
type CascadeConfig struct {
	VoiceID    string  `json:"voice_id"`
	TTSModel   string  `json:"tts_model"`
	Lang       string  `json:"lang"` // base code: si, ta, en
	Speed      float64 `json:"speed"`
	Stability  float64 `json:"stability"`
	Similarity float64 `json:"similarity"`
	Dictionary string  `json:"dict"` // "<id>:<version>"

	LLM      string `json:"llm"`
	LLMSpare string `json:"llm_backup"`
	Thinking string `json:"thinking"`

	STTModel       string   `json:"stt_model"`
	STTBackup      string   `json:"stt_backup"`
	STTLangs       []string `json:"stt_langs"`
	STTBackupAfter int      `json:"stt_backup_after_ms"`
	Vocabulary     []string `json:"vocab"`

	EndSilenceMs  int `json:"end_silence_ms"`
	SpeculativeMs int `json:"speculative_ms"`
	MinSpeechMs   int `json:"min_speech_ms"`
	BargeInMs     int `json:"barge_in_ms"`
	BargeInLevel  int `json:"barge_in_level"` // % of the agent's own level the caller must reach while the agent speaks
	TurnTimeoutS  int `json:"turn_timeout_s"`

	OfficeSound bool `json:"office_sound"` // a soft office sound behind the agent, see package ambience

	NaturalOpening bool `json:"natural_opening"` // see opening.go

	Fallback string `json:"fallback"` // Gemini voice used when this chain can't be used
}

const cascadePrefix = "eltts:"

// ParseCascadeVoiceModel reads voice_model "eltts:{json}". ok is false for anything else, and for a config without a voice.
func ParseCascadeVoiceModel(voiceModel string) (CascadeConfig, bool) {
	var c CascadeConfig
	v := strings.TrimSpace(voiceModel)
	if !strings.HasPrefix(v, cascadePrefix) {
		return c, false
	}
	if json.Unmarshal([]byte(v[len(cascadePrefix):]), &c) != nil || strings.TrimSpace(c.VoiceID) == "" {
		return CascadeConfig{}, false
	}
	c.applyDefaults()
	return c, true
}

func (c *CascadeConfig) applyDefaults() {
	str := func(p *string, d string) {
		if *p = strings.TrimSpace(*p); *p == "" {
			*p = d
		}
	}
	num := func(p *int, d, lo, hi int) {
		if *p == 0 {
			*p = d
		}
		*p = min(max(*p, lo), hi)
	}
	str(&c.TTSModel, "eleven_v4_turbo")
	str(&c.Lang, "si")
	str(&c.LLM, "openai/gpt-6-luna")
	str(&c.LLMSpare, "openai/gpt-6.1-terra")
	str(&c.Thinking, "none")
	str(&c.STTModel, "gemini-transcribe-live-1")
	str(&c.STTBackup, "gemini-transcribe-1")
	if len(c.STTLangs) == 0 { // never empty: automatic detection writes short answers in unrelated languages
		c.STTLangs = []string{"si-LK", "ta-IN"}
	}
	if !(c.Speed >= 1) {
		c.Speed = 1
	}
	c.Speed = min(c.Speed, cascadeMaxSpeed)
	if !(c.Stability > 0 && c.Stability <= 1) {
		c.Stability = 0.5
	}
	if !(c.Similarity > 0 && c.Similarity <= 1) {
		c.Similarity = 0.75
	}
	num(&c.STTBackupAfter, 250, 100, 2000)
	num(&c.EndSilenceMs, 600, 300, 2000)
	num(&c.SpeculativeMs, 300, 100, c.EndSilenceMs)
	num(&c.MinSpeechMs, 200, 60, 1000)
	num(&c.BargeInMs, bargeInMinSpeechMs, 100, 1500)
	num(&c.BargeInLevel, 15, 1, 100)
	num(&c.TurnTimeoutS, 7, 3, 60)
}

// CascadeFallbackVoice is the Gemini voice for a config that asks for the local voice: "eltts:{…}", or the older
// "elevenlabs:<agent id>:<Gemini voice>[:<speed>]" that a not yet recompiled agent may still hold. ok is false for every
// other voice_model.
func CascadeFallbackVoice(voiceModel string) (voice string, ok bool) {
	v := strings.TrimSpace(voiceModel)
	if strings.HasPrefix(v, cascadePrefix) {
		c, _ := ParseCascadeVoiceModel(v)
		return strings.TrimSpace(c.Fallback), true
	}
	if strings.HasPrefix(v, "elevenlabs:") {
		if p := strings.Split(v, ":"); len(p) >= 3 {
			return strings.TrimSpace(p[2]), true
		}
		return "", true
	}
	return "", false
}
