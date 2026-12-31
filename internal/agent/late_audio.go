package agent

import (
	"sync/atomic"
	"time"
)

// lateAudio is told by the call when a piece of the caller's speech is missing and expected any moment. Until it is there
// (or given up on) the quiet line isn't the caller being silent. Calls on a good line never use it.
type lateAudio struct {
	until atomic.Int64 // unix nanoseconds; 0 = nothing was ever late on this call
}

// CallerAudioLate: caller audio is being held back for at most wait; 0 = it goes on.
func (l *lateAudio) CallerAudioLate(wait time.Duration) {
	l.until.Store(time.Now().Add(wait).UnixNano())
}

func (l *lateAudio) waiting(now time.Time) bool { return now.UnixNano() < l.until.Load() }

// badLine: something was late before on this call.
func (l *lateAudio) badLine() bool { return l.until.Load() != 0 }
