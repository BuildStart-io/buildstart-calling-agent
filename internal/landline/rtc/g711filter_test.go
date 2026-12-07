package rtc

import (
	"io"
	"testing"

	"github.com/pion/interceptor"
)

func TestG711FilterSkipsComfortNoiseAndDTMF(t *testing.T) {
	packets := [][]byte{
		{0x80, 13, 0, 1},  // comfort noise first (the case that made Pion drop the whole stream)
		{0x80, 101, 0, 2}, // DTMF event
		{0x80, 8, 0, 3},   // PCMA
		{0x80, 0x80 | 13, 0, 4},
		{0x80, 0, 0, 5}, // PCMU
	}
	i := 0
	src := interceptor.RTPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		if i >= len(packets) {
			return 0, a, io.EOF
		}
		n := copy(b, packets[i])
		i++
		return n, a, nil
	})
	r := filterG711(src)
	buf := make([]byte, 16)
	var got []byte
	for {
		n, _, err := r.Read(buf, nil)
		if err != nil {
			break
		}
		got = append(got, buf[3])
		_ = n
	}
	if string(got) != string([]byte{3, 5}) {
		t.Fatalf("passed packets %v, want [3 5]", got)
	}
}
