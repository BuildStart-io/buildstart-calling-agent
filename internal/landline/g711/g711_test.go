package g711

import "testing"

func TestUlawKnownValues(t *testing.T) {
	cases := map[int16]byte{0: 0xFF, -1: 0x7F, 32767: 0x80, -32768: 0x00}
	for in, want := range cases {
		if got := EncodeUlaw(in); got != want {
			t.Errorf("EncodeUlaw(%d)=%#x want %#x", in, got, want)
		}
	}
	if DecodeUlaw(0xFF) != 0 {
		t.Errorf("DecodeUlaw(0xFF)=%d want 0", DecodeUlaw(0xFF))
	}
}

func TestAlawKnownValues(t *testing.T) {
	if got := EncodeAlaw(0); got != 0xD5 {
		t.Errorf("EncodeAlaw(0)=%#x want 0xd5", got)
	}
	if got := EncodeAlaw(32767); got != 0xAA {
		t.Errorf("EncodeAlaw(32767)=%#x want 0xaa", got)
	}
	if got := EncodeAlaw(-32768); got != 0x2A {
		t.Errorf("EncodeAlaw(-32768)=%#x want 0x2a", got)
	}
}

// Every codeword must decode then re-encode to itself, and round trips must stay within G.711 quantisation error.
func TestRoundTrip(t *testing.T) {
	for _, c := range []Codec{PCMU, PCMA} {
		for b := 0; b < 256; b++ {
			s := c.Decode(nil, []byte{byte(b)})[0]
			back := c.Encode(nil, []int16{s})[0]
			if c == PCMU && (b == 0x7F) { // μ-law has two zeros (0xFF, 0x7F)
				continue
			}
			if back != byte(b) {
				t.Fatalf("codec %d: code %#x -> %d -> %#x", c, b, s, back)
			}
		}
		for s := -32768; s <= 32767; s += 7 {
			got := c.Decode(nil, c.Encode(nil, []int16{int16(s)}))[0]
			diff := int(got) - s
			if diff < 0 {
				diff = -diff
			}
			limit := 1 + abs(s)/16 + 16
			if diff > limit {
				t.Fatalf("codec %d: %d -> %d (diff %d > %d)", c, s, got, diff, limit)
			}
		}
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}
