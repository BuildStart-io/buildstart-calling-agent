package call

import (
	"log/slog"
	"math"
	"math/rand"
	"slices"
	"sync"
	"testing"
	"time"

	"wacalls/internal/voip/core"
	"wacalls/internal/voip/media"
)

// callerAudio returns a call that can hear, and n encrypted packets of a caller's changing tone.
func callerAudio(t *testing.T, n int) (*CallManager, [][]byte) {
	t.Helper()
	key := core.SrtpKeyingMaterial{MasterKey: make([]byte, 16), MasterSalt: make([]byte, 14)}
	phone, err := media.NewSrtpSession(key, key, core.SRTPSendAuthTagLen, core.SRTPRecvAuthTagLen)
	if err != nil {
		t.Fatal(err)
	}
	ours, _ := media.NewSrtpSession(key, key, core.SRTPSendAuthTagLen, core.SRTPRecvAuthTagLen)
	enc, err := media.NewMLowCodec(media.DefaultCodecOptions)
	if err != nil {
		t.Fatal(err)
	}
	dec, _ := media.NewMLowCodec(media.DefaultCodecOptions)
	rtp := media.NewWhatsAppOpusSession(77)
	var packets [][]byte
	for i := range n {
		pcm := make([]float32, 960)
		for k := range pcm {
			at := float64(i*960+k) / 16000
			pcm[k] = float32(0.3 * math.Sin(2*math.Pi*(150+20*float64(i%9))*at))
		}
		payload, err := enc.Encode(pcm)
		if err != nil {
			t.Fatal(err)
		}
		data, err := phone.Protect(rtp.CreatePacket(slices.Clone(payload), false))
		if err != nil {
			t.Fatal(err)
		}
		packets = append(packets, data)
	}
	m := &CallManager{log: slog.Default(), srtpSession: ours, codec: dec, actualPeerSet: true, peerSsrcs: []uint32{77}}
	m.diag.begin()
	return m, packets
}

type heardAudio struct {
	mu    sync.Mutex
	pcm   []float32
	waits []time.Duration
}

func listen(m *CallManager) *heardAudio {
	h := &heardAudio{}
	m.OnPeerAudio = func(p []float32) { h.mu.Lock(); h.pcm = append(h.pcm, p...); h.mu.Unlock() }
	m.OnPeerAudioLate = func(w time.Duration) { h.mu.Lock(); h.waits = append(h.waits, w); h.mu.Unlock() }
	return h
}

func TestScrambledAudioIsHeardInOrder(t *testing.T) {
	good, packets := callerAudio(t, 60)
	want := listen(good)
	for _, p := range packets {
		good.onRelayData(p)
	}
	if len(want.pcm) != 60*960 || len(want.waits) != 0 {
		t.Fatalf("good line: %d samples, waits %v", len(want.pcm), want.waits)
	}
	if d := good.Diagnostics(nil); d.AudioLate != 0 || d.AudioMissed != 0 || d.AudioDecoded != 60 {
		t.Fatalf("good line: %+v", d)
	}

	bad, packets := callerAudio(t, 60)
	got := listen(bad)
	rnd := rand.New(rand.NewSource(1))
	for i := 1; i+8 < len(packets); i += 8 { // the first packet is on time, later ones up to 7 places late
		rnd.Shuffle(8, func(a, b int) { packets[i+a], packets[i+b] = packets[i+b], packets[i+a] })
	}
	for _, p := range packets {
		bad.onRelayData(p)
	}
	if !slices.Equal(got.pcm, want.pcm) {
		t.Fatal("scrambled packets did not give the same sound as packets in order")
	}
	if len(got.waits) == 0 || got.waits[0] <= 0 || got.waits[len(got.waits)-1] != 0 {
		t.Fatalf("the agent must hear about each wait and its end: %v", got.waits)
	}
	if d := bad.Diagnostics(nil); d.AudioLate == 0 || d.AudioMissed != 0 || d.AudioDecoded != 60 {
		t.Fatalf("%+v", d)
	}
}

func TestLostAudioIsSkippedAfterTheWait(t *testing.T) {
	m, p := callerAudio(t, 6)
	h := listen(m)
	count := func() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.pcm) / 960 }
	for _, i := range []int{0, 1, 3, 4} {
		m.onRelayData(p[i])
	}
	if count() != 2 {
		t.Fatalf("%d frames before the wait is over", count())
	}
	time.Sleep(media.ReorderWait + 150*time.Millisecond)
	if count() != 4 {
		t.Fatalf("%d frames after the wait", count())
	}
	m.onRelayData(p[2]) // much too late
	m.onRelayData(p[5])
	if d := m.Diagnostics(nil); count() != 5 || d.AudioMissed != 1 || d.AudioLate != 1 {
		t.Fatalf("%d frames, %+v", count(), d)
	}
}

func TestWaitingAudioEndsWithTheCall(t *testing.T) {
	m, p := callerAudio(t, 4)
	h := listen(m)
	m.onRelayData(p[0])
	m.onRelayData(p[2])
	m.mu.Lock() // what cleanupMedia does
	m.srtpSession, m.codec, m.inbox = nil, nil, nil
	m.mu.Unlock()
	time.Sleep(media.ReorderWait + 100*time.Millisecond)
	if len(h.pcm) != 960 {
		t.Fatalf("audio after the call ended: %d", len(h.pcm))
	}
}

func TestAudioFromSeveralRelaysAtOnce(t *testing.T) {
	m, p := callerAudio(t, 60)
	h := listen(m)
	m.onRelayData(p[0])
	var wg sync.WaitGroup
	for r := range 3 {
		wg.Go(func() {
			for i := 1 + r; i < len(p); i += 3 {
				m.onRelayData(p[i])
			}
		})
	}
	wg.Wait()
	if len(h.pcm) != 60*960 {
		t.Fatalf("%d frames", len(h.pcm)/960)
	}
}
