package call

import (
	"testing"

	"wacalls/internal/ambience"
)

type listenCodec struct{ got [][]float32 }

func (c *listenCodec) Encode(pcm []float32) ([]byte, error) {
	c.got = append(c.got, append([]float32(nil), pcm...))
	return []byte{1}, nil
}
func (c *listenCodec) Decode([]byte) ([]float32, error) { return nil, nil }
func (c *listenCodec) FrameSize() int                   { return 960 }
func (c *listenCodec) SampleRate() int                  { return 16000 }
func (c *listenCodec) Close()                           {}

func TestAmbience(t *testing.T) {
	c := &listenCodec{}
	m := &CallManager{codec: c}
	silence, voice := make([]float32, 960), make([]float32, 960)
	for i := range voice {
		voice[i] = 0.25
	}
	all := func(f []float32, v float32) bool {
		for _, x := range f {
			if x != v {
				return false
			}
		}
		return true
	}
	_, _ = m.encodeLocked(silence)
	_, _ = m.encodeLocked(voice)
	if !all(c.got[0], 0) || !all(c.got[1], 0.25) {
		t.Fatal("a call without the office sound must send its audio unchanged")
	}
	m.SetAmbience(ambience.New(16000))
	for range 40 { // she is silent, then talks: the sound goes on, and the shared silence stays silent
		_, _ = m.encodeLocked(silence)
		_, _ = m.encodeLocked(voice)
	}
	if n := len(c.got); all(c.got[n-2], 0) || all(c.got[n-1], 0.25) {
		t.Fatal("the office sound is missing")
	}
	if !all(silence, 0) || !all(voice, 0.25) {
		t.Fatal("the frame itself was changed")
	}
	if m.IsPlayingAudio() {
		t.Fatal("the office sound must not count as the agent speaking")
	}
}
