package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"wacalls/internal/voip/media"

	"github.com/coder/websocket"
)

// Listening for CascadeAgent: gemini-transcribe-live-1 over the Live WebSocket, one connection per caller turn (a shared
// connection was dropped by Google in almost half of the test calls), with gemini-transcribe-1 as the backup.

const (
	geminiWSBase   = "wss://generativelanguage.googleapis.com"
	geminiHTTPBase = "https://generativelanguage.googleapis.com"
	// earMaxAge: Google closes a Live connection after 10 minutes, so an unused spare is replaced before that.
	earMaxAge       = 8 * time.Minute
	sttTotalTimeout = 6 * time.Second
	sttBackupTries  = 4
	sttSecondWait   = 2 * time.Second // for the live model's second try, when the backup has had too many requests
)

type sttConfig struct {
	apiKey, model, backup string
	langs, vocab          []string
	backupAfter           time.Duration
	wsBase, httpBase      string
	http                  *http.Client
	log                   *sttLog
}

// ear is one transcription connection, for one caller turn.
type ear struct {
	link  *wsLink
	final chan string
	lang  string // languages it was opened with, joined

	no           int // for the log: the call's how many-th connection
	ready, inUse atomic.Bool
	last         atomic.Value // string: the kind of the last message that had no words
}

func openEar(ctx context.Context, c sttConfig) *ear {
	e := &ear{final: make(chan string, 8), lang: strings.Join(c.langs, ","), no: c.log.count("connections")}
	transcription := map[string]any{"languageCodes": c.langs}
	if len(c.vocab) > 0 {
		transcription["customVocabulary"] = c.vocab
	}
	setup := map[string]any{"setup": map[string]any{
		"model":                   "models/" + strings.TrimPrefix(c.model, "models/"),
		"generationConfig":        map[string]any{"responseModalities": []string{"TEXT"}},
		"inputAudioTranscription": transcription,
		// Our own detector says when the caller starts and stops: faster, and short answers are heard better.
		"realtimeInputConfig": map[string]any{"automaticActivityDetection": map[string]any{"disabled": true}},
	}}
	e.link = openLink(ctx, wsLinkOptions{
		dial: func(ctx context.Context) (*websocket.Conn, error) {
			conn, resp, err := websocket.Dial(ctx, c.wsBase+"/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent",
				&websocket.DialOptions{HTTPHeader: http.Header{"X-Goog-Api-Key": {c.apiKey}}})
			if err != nil && resp != nil && resp.Body != nil {
				if raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10)); len(raw) > 0 {
					err = fmt.Errorf("%w: %s", err, googleReason(raw))
				}
			}
			return conn, err
		},
		first: setup, waitReady: true,
		onMessage: func(l *wsLink, data []byte) {
			var m struct {
				SetupComplete *struct{} `json:"setupComplete"`
				ServerContent *struct {
					InputTranscription *struct {
						Text string `json:"text"`
					} `json:"inputTranscription"`
				} `json:"serverContent"`
			}
			if json.Unmarshal(data, &m) != nil {
				e.last.Store(messageKind(data))
				return
			}
			if m.SetupComplete != nil {
				if !e.ready.Swap(true) {
					c.log.log.Info("transcribe: live connected", "conn", e.no, "ms", time.Since(l.born).Milliseconds(), "model", c.model, "langs", e.lang)
				}
				l.MarkReady()
			} else if m.ServerContent == nil || m.ServerContent.InputTranscription == nil || strings.TrimSpace(m.ServerContent.InputTranscription.Text) == "" {
				e.last.Store(messageKind(data))
			}
			if m.ServerContent != nil && m.ServerContent.InputTranscription != nil {
				if t := strings.TrimSpace(m.ServerContent.InputTranscription.Text); t != "" {
					select {
					case e.final <- t:
					default:
					}
				}
			}
		},
	})
	go c.log.watch(e)
	return e
}

func (e *ear) usable(langs []string) bool {
	return e != nil && !e.link.Dead() && time.Since(e.link.born) < earMaxAge && e.lang == strings.Join(langs, ",")
}

func (e *ear) Start() {
	e.inUse.Store(true)
	e.link.Send(map[string]any{"realtimeInput": map[string]any{"activityStart": map[string]any{}}})
}

func (e *ear) End() {
	e.link.Send(map[string]any{"realtimeInput": map[string]any{"activityEnd": map[string]any{}}})
}

// Audio sends caller audio, in pieces of at most half a second.
func (e *ear) Audio(pcm []float32) {
	const piece = ttsSampleRate / 2
	for len(pcm) > 0 {
		n := min(len(pcm), piece)
		e.link.Send(map[string]any{"realtimeInput": map[string]any{"audio": map[string]any{
			"data": base64.StdEncoding.EncodeToString(media.PCMFloat32ToInt16LE(pcm[:n])), "mimeType": "audio/pcm;rate=16000"}}})
		pcm = pcm[n:]
	}
}

func (e *ear) Close() { e.link.Close() }

// heard is what came out of one caller turn. Empty text without an error means there were no words (noise).
type heard struct {
	text   string
	source string // "live" or "backup"
	ms     int64
	err    error
}

// hear waits for the text of a turn whose audio has been sent and ended. If the live model is late or drops the connection,
// the same audio also goes to the backup model, and whichever answers first is used. If the backup has had too many requests,
// the live model, which has a limit of its own, hears the audio a second time.
func hear(ctx context.Context, e *ear, audio []float32, c sttConfig) heard {
	var g hearing
	h := hearTurn(ctx, e, audio, c, &g)
	c.log.turn(e, &g, h, len(audio), ctx.Err() != nil)
	return h
}

// hearTurn does the work of hear; g is only for the log.
func hearTurn(ctx context.Context, e *ear, audio []float32, c sttConfig, g *hearing) heard {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, sttTotalTimeout)
	defer cancel()
	done := func(text, source string, err error) heard {
		return heard{text: text, source: source, ms: time.Since(started).Milliseconds(), err: err}
	}
	late := time.NewTimer(c.backupAfter)
	defer late.Stop()
	dead := e.link.dead
	select {
	case t := <-e.final:
		g.liveHeard = true
		return done(e.collect(t), "live", nil)
	case <-late.C:
	case <-dead:
		select { // text may have arrived just before the close
		case t := <-e.final:
			g.liveHeard = true
			return done(t, "live", nil)
		default:
		}
		dead = nil
	case <-ctx.Done():
		return done("", "live", ctx.Err())
	}

	type result struct {
		text string
		err  error
	}
	backup := make(chan result, 1)
	g.backup, g.backupAt = "unanswered", time.Now() // until it answers: the live model can be faster
	go func() {
		t, err := transcribeClip(ctx, audio, c)
		backup <- result{t, err}
	}()
	var grace <-chan time.Time
	var backupErr error
	var second *ear
	var secondFinal chan string
	for {
		select {
		case t := <-e.final:
			g.liveHeard = true
			return done(e.collect(t), "live", nil)
		case t := <-secondFinal:
			g.second = "heard"
			return done(second.collect(t), "live", nil)
		case r := <-backup:
			g.backupAnswered(r.text, r.err)
			if r.text != "" {
				return done(r.text, "backup", nil)
			}
			if backupErr = r.err; r.err == nil {
				grace = time.After(100 * time.Millisecond) // both agree there were no words, unless the live text is just landing
			} else if errors.Is(r.err, errTooManyRequests) {
				g.second = "no_text"
				second = openEar(ctx, c)
				defer second.Close()
				second.Start()
				second.Audio(audio)
				second.End()
				secondFinal, grace = second.final, time.After(sttSecondWait)
			} else if dead == nil {
				return done("", "backup", r.err)
			} else {
				grace = time.After(1500 * time.Millisecond)
			}
			backup = nil
		case <-dead:
			dead = nil
			if backup == nil && backupErr != nil && second == nil {
				return done("", "live", backupErr)
			}
		case <-grace:
			if backupErr != nil {
				backupErr = fmt.Errorf("%w: %w", errNothingHeard, backupErr)
			}
			return done("", "backup", backupErr)
		case <-ctx.Done():
			return done("", "live", ctx.Err())
		}
	}
}

// collect adds further pieces of the same turn that are already there (a long turn can come in more than one).
func (e *ear) collect(text string) string {
	for {
		select {
		case t := <-e.final:
			text += " " + t
		case <-time.After(20 * time.Millisecond):
			return text
		}
	}
}

var errTranscriberBusy = errors.New("transcriber busy")

// errTooManyRequests: our own limit at Google is used up. Asking again within the same second was refused every time.
var errTooManyRequests = fmt.Errorf("%w: HTTP 429", errTranscriberBusy)

// errNothingHeard: the live model is connected and gave no text, and the backup couldn't be asked.
var errNothingHeard = errors.New("no words heard")

// transcribeClip sends the whole turn to the clip model. Google sometimes answers "high demand"; asking again straight away
// recovered every clip in the tests.
func transcribeClip(ctx context.Context, audio []float32, c sttConfig) (string, error) {
	body, err := json.Marshal(map[string]any{
		"contents": []any{map[string]any{"parts": []any{map[string]any{"inlineData": map[string]any{
			"mimeType": "audio/wav", "data": base64.StdEncoding.EncodeToString(wavBytes(audio))}}}}},
		"generationConfig": map[string]any{"audioTranscriptionConfig": map[string]any{"languageCodes": c.langs}},
	})
	if err != nil {
		return "", err
	}
	for try := 1; ; try++ {
		started := time.Now()
		text, retry, err := transcribeOnce(ctx, body, c)
		if err != nil && ctx.Err() == nil {
			c.log.count("backup_requests_failed")
			c.log.log.Warn("transcribe: backup request failed", "try", try, "ms", time.Since(started).Milliseconds(), "model", c.backup, "err", c.log.why(err))
		}
		if err == nil || !retry || try >= sttBackupTries {
			return text, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func transcribeOnce(ctx context.Context, body []byte, c sttConfig) (text string, retry bool, err error) {
	u := c.httpBase + "/v1beta/models/" + strings.TrimPrefix(c.backup, "models/") + ":generateContent"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", c.apiKey)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", ctx.Err() == nil, fmt.Errorf("transcribe clip: %s", redactErr(err))
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusTooManyRequests {
			return "", false, fmt.Errorf("%w: %s", errTooManyRequests, googleReason(raw))
		}
		if resp.StatusCode >= 500 {
			return "", true, fmt.Errorf("%w: HTTP %d: %s", errTranscriberBusy, resp.StatusCode, googleReason(raw))
		}
		return "", false, fmt.Errorf("transcribe clip: HTTP %d: %s", resp.StatusCode, googleReason(raw))
	}
	var out struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", true, errors.New("transcribe clip: unreadable answer")
	}
	for _, cand := range out.Candidates {
		for _, p := range cand.Content.Parts {
			text += p.Text
		}
	}
	return strings.TrimSpace(text), false, nil
}

func wavBytes(pcm []float32) []byte {
	data := media.PCMFloat32ToInt16LE(pcm)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+len(data)))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, struct {
		Size            uint32
		Format, Chans   uint16
		Rate, ByteRate  uint32
		Align, BitDepth uint16
	}{16, 1, 1, 16000, 32000, 2, 16})
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(data)))
	b.Write(data)
	return b.Bytes()
}
