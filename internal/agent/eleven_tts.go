package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"wacalls/internal/voip/media"

	"github.com/coder/websocket"
)

// Speaking for CascadeAgent: ElevenLabs Text to Dialogue over WebSocket, the only ElevenLabs socket that accepts the v4
// models. One connection per reply; it has no cancel message, so an interrupted reply simply closes its connection.

const (
	elevenLabsBase     = "https://api.elevenlabs.io"
	ttsSampleRate      = 16000
	ttsCreditsPerChar  = 0.22      // eleven_v4_turbo, measured
	ttsDollarsPerCred  = 0.0001818 // Creator plan
	mouthMaxAge        = 9 * time.Minute
	ttsLineTimeout     = 12 * time.Second
	ttsKeepAliveEvery  = 12 * time.Second // the server closes after 20 s without a message
	ttsCacheMaxEntries = 80
)

type ttsConfig struct {
	apiKey, voiceID, model, dict, lang string
	stability, similarity              float64
	base                               string
}

// mouth is one speaking connection.
type mouth struct {
	link    *wsLink
	voiceID string
	lang    string
	newTurn bool
	waiting string // see joinCustomers
	sink    atomic.Pointer[mouthSink]
}

type mouthSink struct {
	audio    func(pcm []float32)
	turnDone func() // all audio up to the last Finish has arrived
}

func openMouth(ctx context.Context, c ttsConfig) *mouth {
	m := &mouth{voiceID: c.voiceID, lang: c.lang, newTurn: true}
	first := map[string]any{"voices": []string{c.voiceID}, "voice_settings": map[string]any{"stability": c.stability, "similarity": c.similarity}}
	if id, ver, ok := strings.Cut(c.dict, ":"); ok && id != "" && ver != "" {
		first["pronunciation_dictionary_locators"] = []any{map[string]any{"pronunciation_dictionary_id": id, "version_id": ver}}
	}
	q := url.Values{"model_id": {c.model}, "output_format": {"pcm_16000"}, "language_code": {c.lang}}
	m.link = openLink(ctx, wsLinkOptions{
		dial: func(ctx context.Context) (*websocket.Conn, error) {
			conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.base, "http")+"/v1/text-to-dialogue/stream-input?"+q.Encode(),
				&websocket.DialOptions{HTTPHeader: http.Header{"xi-api-key": {c.apiKey}}})
			return conn, err
		},
		first: first, keepAlive: map[string]any{"keep_alive": true}, aliveEvery: ttsKeepAliveEvery,
		onMessage: func(l *wsLink, data []byte) {
			var msg struct {
				Audio    string `json:"audio"`
				TurnDone bool   `json:"is_final_audio_for_turn"`
				Final    bool   `json:"is_final"`
				Message  string `json:"message"`
				Error    string `json:"error"`
			}
			if json.Unmarshal(data, &msg) != nil {
				return
			}
			if msg.Error != "" || (msg.Message != "" && msg.Audio == "") {
				l.fail(fmt.Errorf("elevenlabs: %s %.200s", msg.Error, msg.Message))
				return
			}
			s := m.sink.Load()
			if s == nil {
				return
			}
			if msg.Audio != "" {
				if raw, err := base64.StdEncoding.DecodeString(msg.Audio); err == nil && len(raw) >= 2 {
					s.audio(media.PCMInt16LEToFloat32(raw))
				}
			}
			if msg.TurnDone || msg.Final {
				s.turnDone()
			}
		},
	})
	return m
}

func (m *mouth) usable(lang string) bool {
	return m != nil && !m.link.Dead() && time.Since(m.link.born) < mouthMaxAge && m.lang == lang
}

func (m *mouth) Say(text string) {
	text, m.waiting = joinCustomers(m.waiting + text)
	m.send(text)
}

func (m *mouth) send(text string) {
	if text == "" {
		return
	}
	m.link.Send(map[string]any{"inputs": []any{map[string]any{"text": text, "voice_id": m.voiceID, "new_turn": m.newTurn}}})
	m.newTurn = false
}

// Finish speaks whatever is still waiting; turnDone follows its last audio.
func (m *mouth) Finish() {
	m.send(m.waiting)
	m.waiting = ""
	m.link.Send(map[string]any{"flush": true})
	m.newTurn = true
}

func (m *mouth) Close() { m.link.Close() }

// speakLine returns the audio of one complete line.
func speakLine(ctx context.Context, c ttsConfig, text string) ([]float32, error) {
	ctx, cancel := context.WithTimeout(ctx, ttsLineTimeout)
	defer cancel()
	m := openMouth(ctx, c)
	defer m.Close()
	var mu sync.Mutex
	var pcm []float32
	done := make(chan struct{})
	var once sync.Once
	m.sink.Store(&mouthSink{audio: func(p []float32) { mu.Lock(); pcm = append(pcm, p...); mu.Unlock() }, turnDone: func() { once.Do(func() { close(done) }) }})
	m.Say(text)
	m.Finish()
	select {
	case <-done:
	case <-m.link.dead:
		if err := m.link.Err(); err != nil && !errors.Is(err, errLinkClosed) {
			return nil, err
		}
		return nil, errors.New("elevenlabs: connection closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pcm) == 0 {
		return nil, errors.New("elevenlabs: no audio")
	}
	return pcm, nil
}

// ttsCache keeps fixed lines (greetings, "one moment") so that repeat calls neither wait nor pay for them.
type ttsCache struct {
	mu    sync.Mutex
	lines map[string][]float32
	order []string
}

var spokenLines = &ttsCache{lines: map[string][]float32{}}

func (c ttsConfig) cacheKey(text string) string {
	return fmt.Sprintf("%s|%s|%s|%s|%g|%g|%s", c.voiceID, c.model, c.lang, c.dict, c.stability, c.similarity, text)
}

func (t *ttsCache) get(key string) []float32 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lines[key]
}

func (t *ttsCache) put(key string, pcm []float32) {
	if len(pcm) == 0 || len(pcm) > 60*ttsSampleRate {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, ok := t.lines[key]; !ok {
		t.order = append(t.order, key)
		if len(t.order) > ttsCacheMaxEntries {
			delete(t.lines, t.order[0])
			t.order = t.order[1:]
		}
	}
	t.lines[key] = pcm
}

func ttsCost(chars int) float64 { return float64(chars) * ttsCreditsPerChar * ttsDollarsPerCred }

func runeCount(s string) int { return utf8.RuneCountInString(s) }
