package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// The server log of everything the transcribers do, to see why a caller wasn't heard. Every line starts with "transcribe:" and
// has the call id. The caller's words are left out (they are in the call's transcript); only their length is written.
//
//	transcribe: live connected        a connection to the live model is ready
//	transcribe: live connection lost  Google refused or closed it, with its reason
//	transcribe: backup request failed one refused or failed request to the backup model, with Google's reason
//	transcribe: turn                  one for each time the caller's speech was sent: who heard it, how fast, what went wrong
//	transcribe: call summary          the counts of the whole call
type sttLog struct {
	log *slog.Logger
	key string

	mu sync.Mutex
	n  map[string]int
}

func newSTTLog(log *slog.Logger, key string) *sttLog {
	return &sttLog{log: log, key: key, n: map[string]int{}}
}

// count adds one and returns the new count.
func (l *sttLog) count(what string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n[what]++
	return l.n[what]
}

// why is an error for the log. Google sometimes quotes the API key in its reason.
func (l *sttLog) why(err error) string {
	s := redactErr(err)
	if l.key != "" {
		s = strings.ReplaceAll(s, l.key, "***")
	}
	return fmt.Sprintf("%.500s", s)
}

func (l *sttLog) summary() {
	l.mu.Lock()
	names := make([]string, 0, len(l.n))
	for k := range l.n {
		names = append(names, k)
	}
	sort.Strings(names)
	args := make([]any, 0, 2*len(names))
	for _, k := range names {
		args = append(args, k, l.n[k])
	}
	l.mu.Unlock()
	l.log.Info("transcribe: call summary", args...)
}

// watch writes down why Google refused or closed a live connection. Closing it ourselves is not written.
func (l *sttLog) watch(e *ear) {
	<-e.link.dead
	err := e.link.Err()
	if errors.Is(err, errLinkClosed) || errors.Is(err, context.Canceled) {
		return
	}
	l.count("connections_lost")
	l.log.Warn("transcribe: live connection lost", "conn", e.no, "was_ready", e.ready.Load(), "in_use", e.inUse.Load(),
		"age_ms", time.Since(e.link.born).Milliseconds(), "err", l.why(err))
}

// hearing is what happened to one piece of the caller's speech, for the log.
type hearing struct {
	liveHeard      bool
	backup, second string // "" = not asked
	backupAt       time.Time
	backupMs       int64
	backupErr      error
}

// backupAnswered notes how the backup's request ended.
func (g *hearing) backupAnswered(text string, err error) {
	g.backupMs, g.backupErr = time.Since(g.backupAt).Milliseconds(), err
	switch {
	case errors.Is(err, errTooManyRequests):
		g.backup = "refused"
	case err != nil:
		g.backup = "failed"
	case text == "":
		g.backup = "no_words"
	default:
		g.backup = "heard"
	}
}

func (l *sttLog) turn(e *ear, g *hearing, h heard, samples int, cancelled bool) {
	live := "no_text" // connected, but it sent no words until the turn was over
	switch {
	case g.liveHeard:
		live = "heard"
	case cancelled:
		live = "cancelled"
	case e.link.Dead() && e.ready.Load():
		live = "lost"
	case e.link.Dead():
		live = "not_connected"
	case !e.ready.Load():
		live = "still_connecting"
	}
	result := "heard"
	switch {
	case cancelled && h.text == "":
		result = "cancelled" // the caller went on talking, and all of it is heard again; or the call ended
	case h.err != nil:
		result = "failed"
	case h.text == "":
		result = "no_words"
	}
	by := h.source
	if h.text == "" {
		by = "nobody"
	}
	args := []any{"n", l.count("turns"), "result", result, "by", by, "ms", h.ms, "speech_ms", samples * 1000 / ttsSampleRate,
		"chars", runeCount(h.text), "live", live, "conn", e.no, "conn_age_ms", time.Since(e.link.born).Milliseconds()}
	l.count("turns_" + result)
	l.count("live_" + live)
	if last, _ := e.last.Load().(string); last != "" && !g.liveHeard {
		args = append(args, "live_last_message", last)
	}
	if live == "lost" || live == "not_connected" {
		args = append(args, "live_err", l.why(e.link.Err()))
	}
	if g.backup != "" {
		l.count("backup_" + g.backup)
		args = append(args, "backup", g.backup, "backup_ms", g.backupMs)
		if g.backupErr != nil {
			args = append(args, "backup_err", l.why(g.backupErr))
		}
	}
	if g.second != "" {
		l.count("second_try_" + g.second)
		args = append(args, "second_try", g.second)
	}
	level := slog.LevelInfo
	if result == "failed" {
		level = slog.LevelWarn
		args = append(args, "err", l.why(h.err))
	}
	l.log.Log(context.Background(), level, "transcribe: turn", args...)
}

// googleReason is the useful part of an error answer: the message, and which limit was reached.
func googleReason(raw []byte) string {
	var m struct {
		Error struct {
			Status, Message string
			Details         []struct {
				RetryDelay string
				Violations []struct{ QuotaID, QuotaValue string }
			}
		}
	}
	if json.Unmarshal(raw, &m) != nil || m.Error.Message == "" {
		return string(raw) // why shortens it, after hiding the key
	}
	s := ""
	for _, d := range m.Error.Details {
		for _, v := range d.Violations {
			s += fmt.Sprintf("limit %s = %s; ", v.QuotaID, v.QuotaValue)
		}
		if d.RetryDelay != "" {
			s += "retry after " + d.RetryDelay + "; "
		}
	}
	return s + m.Error.Status + ": " + m.Error.Message
}

// messageKind names a message without its content, e.g. "serverContent.turnComplete".
func messageKind(data []byte) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return "unreadable"
	}
	var kinds []string
	for k, v := range m {
		var in map[string]json.RawMessage
		if k == "serverContent" && json.Unmarshal(v, &in) == nil && len(in) > 0 {
			for f := range in {
				kinds = append(kinds, k+"."+f)
			}
			continue
		}
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	return strings.Join(kinds, ",")
}
