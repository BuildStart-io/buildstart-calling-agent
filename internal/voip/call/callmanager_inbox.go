package call

import (
	"sync"
	"time"

	"wacalls/internal/voip/media"
)

// audioInbox holds the caller audio of one call that waits for a missing packet. Its lock also makes sure that packets are
// decoded one after the other. It is taken before CallManager.mu, never while holding it.
type audioInbox struct {
	mu    sync.Mutex
	order media.Reorder
	timer *time.Timer
	late  bool // the agent was told that audio is missing
}

func (m *CallManager) receiveAudio(in *audioInbox, ssrc uint32, seq uint16, data []byte) {
	in.mu.Lock()
	defer in.mu.Unlock()
	now := time.Now()
	ready := append(in.order.Expire(now), in.order.Push(ssrc, seq, data, now)...)
	m.playReady(in, ready)
}

// audioTimeout runs when a missing packet didn't come in time.
func (m *CallManager) audioTimeout(in *audioInbox) {
	in.mu.Lock()
	defer in.mu.Unlock()
	m.mu.Lock()
	current := m.inbox == in
	m.mu.Unlock()
	if current {
		m.playReady(in, in.order.Expire(time.Now()))
	}
}

func (m *CallManager) playReady(in *audioInbox, ready [][]byte) {
	for _, data := range ready {
		m.playPacket(data)
	}
	m.diag.mu.Lock()
	m.diag.late += in.order.Late
	m.diag.missed += in.order.Missed
	m.diag.mu.Unlock()
	in.order.Late, in.order.Missed = 0, 0

	if in.timer != nil {
		in.timer.Stop()
		in.timer = nil
	}
	until, waiting := in.order.Deadline()
	var wait time.Duration
	if waiting {
		wait = max(time.Until(until), time.Millisecond)
		in.timer = time.AfterFunc(wait, func() { m.audioTimeout(in) })
	}
	if (waiting || in.late) && m.OnPeerAudioLate != nil {
		m.OnPeerAudioLate(wait)
	}
	in.late = waiting
}
