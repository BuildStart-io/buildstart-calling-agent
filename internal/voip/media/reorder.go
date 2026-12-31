package media

import (
	"sort"
	"time"
)

const (
	// ReorderWait is how long the packets behind a missing one wait for it. A lost packet that is sent again over a far,
	// lossy line took 0.5 s on average and up to 1.2 s (measured); waiting longer would delay the agent's answer.
	ReorderWait = 800 * time.Millisecond
	reorderJump = 200 // a bigger step in the numbering is a new stream, not a late packet (12 s of speech)
)

// Reorder puts audio packets back in the order they were spoken. WhatsApp's relays deliver a lost packet late, behind newer
// ones, and the decoder needs them in order: each packet builds on the one before. A packet that arrives in order is handed
// on at once, so a good line has no delay. It is not safe for concurrent use.
type Reorder struct {
	started bool
	ssrc    uint32
	next    uint16
	held    map[uint16]heldPacket

	Late   int // packets that arrived behind a newer one
	Missed int // packets given up on, because they didn't arrive in time
}

type heldPacket struct {
	data []byte
	at   time.Time
}

// Push takes one packet and returns the packets that can be decoded now, in order.
func (r *Reorder) Push(ssrc uint32, seq uint16, data []byte, now time.Time) [][]byte {
	step := int(int16(seq - r.next))
	var out [][]byte
	if !r.started || ssrc != r.ssrc || step > reorderJump || step < -reorderJump {
		out = r.drain()
		r.started, r.ssrc, r.next, step = true, ssrc, seq, 0
	}
	if step < 0 { // its place has passed
		r.Late++
		return out
	}
	if step > 0 {
		if r.held == nil {
			r.held = map[uint16]heldPacket{}
		}
		if _, twice := r.held[seq]; !twice {
			if r.newerThan(seq) {
				r.Late++
			}
			r.held[seq] = heldPacket{data, now}
		}
		return out
	}
	if len(r.held) > 0 {
		r.Late++
	}
	r.next++
	return r.follow(append(out, data))
}

// Expire gives up on packets that have been waited for long enough and returns what can be decoded now.
func (r *Reorder) Expire(now time.Time) [][]byte {
	var out [][]byte
	for {
		until, waiting := r.Deadline()
		if !waiting || now.Before(until) {
			return out
		}
		first := r.order()[0]
		r.Missed += int(first - r.next)
		r.next = first
		out = r.follow(out)
	}
}

// Deadline is when Expire has something to do; false when no packet is missing.
func (r *Reorder) Deadline() (time.Time, bool) {
	var first time.Time
	for _, p := range r.held {
		if first.IsZero() || p.at.Before(first) {
			first = p.at
		}
	}
	return first.Add(ReorderWait), len(r.held) > 0
}

func (r *Reorder) newerThan(seq uint16) bool {
	for q := range r.held {
		if int16(q-seq) > 0 {
			return true
		}
	}
	return false
}

// follow adds the held packets that come right after the last one handed on.
func (r *Reorder) follow(out [][]byte) [][]byte {
	for {
		p, ok := r.held[r.next]
		if !ok {
			return out
		}
		delete(r.held, r.next)
		out = append(out, p.data)
		r.next++
	}
}

func (r *Reorder) order() []uint16 {
	seqs := make([]uint16, 0, len(r.held))
	for q := range r.held {
		seqs = append(seqs, q)
	}
	sort.Slice(seqs, func(i, j int) bool { return int16(seqs[i]-seqs[j]) < 0 })
	return seqs
}

func (r *Reorder) drain() (out [][]byte) {
	for _, q := range r.order() {
		out = append(out, r.held[q].data)
	}
	r.held = nil
	return out
}
