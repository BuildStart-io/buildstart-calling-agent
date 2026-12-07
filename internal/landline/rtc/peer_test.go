package rtc

import (
	"context"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wacalls/internal/landline/g711"
)

func toneSource(freq float64) func() []int16 {
	var n int
	return func() []int16 {
		out := make([]int16, FrameSamples)
		for i := range out {
			out[i] = int16(8000 * math.Sin(2*math.Pi*freq*float64(n)/8000))
			n++
		}
		return out
	}
}

type energy struct{ frames, loud atomic.Int64 }

func (e *energy) add(pcm []int16) {
	var s float64
	for _, v := range pcm {
		s += float64(v) * float64(v)
	}
	e.frames.Add(1)
	if math.Sqrt(s/float64(len(pcm))) > 2000 {
		e.loud.Add(1)
	}
}

// Two landline peers talk to each other over loopback with DTLS-SRTP + ICE: proves the offer/answer,
// codec selection and both audio directions.
func TestLoopbackCallBothDirections(t *testing.T) {
	eng, err := NewEngine(Config{IncludeLoopback: true, UDPPortMin: 40000, UDPPortMax: 40100})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	caller, offer, err := eng.Offer(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	if !strings.Contains(offer, "UDP/TLS/RTP/SAVPF") || !strings.Contains(offer, "a=fingerprint") || !strings.Contains(offer, "PCMU/8000") {
		t.Fatalf("offer is not a WebRTC G.711 offer:\n%s", offer)
	}
	if strings.Contains(strings.ToLower(offer), "opus") {
		t.Fatal("only G.711 may be offered")
	}
	callee, answer, err := eng.Answer(ctx, offer)
	if err != nil {
		t.Fatal(err)
	}
	defer callee.Close()
	if !strings.Contains(answer, "a=candidate") {
		t.Fatal("answer must carry candidates (no trickle over SIP)")
	}
	if err := caller.SetAnswer(answer); err != nil {
		t.Fatal(err)
	}
	var atCallee, atCaller energy
	callee.OnAudio = atCallee.add
	caller.OnAudio = atCaller.add
	caller.StartSending(toneSource(440))
	callee.StartSending(toneSource(1000))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if atCallee.loud.Load() > 25 && atCaller.loud.Load() > 25 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if atCallee.loud.Load() <= 25 || atCaller.loud.Load() <= 25 {
		t.Fatalf("audio did not flow: callee got %d/%d loud frames, caller got %d/%d",
			atCallee.loud.Load(), atCallee.frames.Load(), atCaller.loud.Load(), atCaller.frames.Load())
	}
	if callee.SinceLastRTP() > time.Second {
		t.Fatal("watchdog clock not updated")
	}
	st := caller.Stats()
	if st.PacketsIn == 0 || st.PacketsOut == 0 || st.Codec != "audio/PCMU" {
		t.Fatalf("stats %+v", st)
	}
}

func TestPickCodec(t *testing.T) {
	c, err := pickCodec("v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 8 0 101\r\na=rtpmap:8 PCMA/8000\r\na=rtpmap:0 PCMU/8000\r\n")
	if err != nil || c != g711.PCMA {
		t.Fatalf("got %v %v", c, err)
	}
	if _, err := pickCodec("v=0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 111\r\na=rtpmap:111 opus/48000/2\r\n"); err == nil {
		t.Fatal("opus-only offer must be refused")
	}
}

func TestDefaultCandidateFilled(t *testing.T) {
	in := "v=0\r\nc=IN IP4 0.0.0.0\r\nm=audio 9 UDP/TLS/RTP/SAVPF 0 8\r\nc=IN IP4 0.0.0.0\r\n" +
		"a=candidate:1 1 udp 2130706431 10.0.0.5 40001 typ host\r\na=candidate:2 1 udp 1694498815 178.104.127.220 40001 typ srflx raddr 10.0.0.5 rport 40001\r\n"
	out := withDefaultCandidate(in)
	if strings.Contains(out, "0.0.0.0") || !strings.Contains(out, "c=IN IP4 178.104.127.220") || !strings.Contains(out, "m=audio 40001 ") {
		t.Fatalf("not rewritten:\n%s", out)
	}
	if withDefaultCandidate("v=0\r\nc=IN IP4 0.0.0.0\r\n") != "v=0\r\nc=IN IP4 0.0.0.0\r\n" {
		t.Fatal("no candidates must leave SDP unchanged")
	}
}
