// Package g711 implements ITU-T G.711 μ-law (PCMU) and A-law (PCMA) for the landline module.
// Landline-only; the WhatsApp media path does not use it.
package g711

const (
	muBias = 0x84
	muClip = 32635
)

// EncodeUlaw converts one 16-bit linear sample to μ-law.
func EncodeUlaw(s int16) byte {
	v := int(s)
	sign := 0
	if v < 0 {
		v = -v
		sign = 0x80
	}
	if v > muClip {
		v = muClip
	}
	v += muBias
	exp := 7
	for mask := 0x4000; v&mask == 0 && exp > 0; mask >>= 1 {
		exp--
	}
	mant := (v >> (exp + 3)) & 0x0F
	return ^byte(sign | exp<<4 | mant)
}

// DecodeUlaw converts one μ-law byte to a 16-bit linear sample.
func DecodeUlaw(b byte) int16 {
	b = ^b
	sign := b & 0x80
	exp := int(b>>4) & 0x07
	mant := int(b & 0x0F)
	v := ((mant << 3) + muBias) << exp
	v -= muBias
	if sign != 0 {
		return int16(-v)
	}
	return int16(v)
}

// EncodeAlaw converts one 16-bit linear sample to A-law.
func EncodeAlaw(s int16) byte {
	v := int(s)
	sign := 0x80
	if v < 0 {
		v = -v - 1
		sign = 0
	}
	if v > 32767 {
		v = 32767
	}
	var out int
	if v < 256 {
		out = v >> 4
	} else {
		exp := 1
		for t := v >> 8; t > 1; t >>= 1 {
			exp++
		}
		out = exp<<4 | (v>>(exp+3))&0x0F
	}
	return byte(out|sign) ^ 0x55
}

// DecodeAlaw converts one A-law byte to a 16-bit linear sample.
func DecodeAlaw(b byte) int16 {
	b ^= 0x55
	sign := b & 0x80
	exp := int(b>>4) & 0x07
	mant := int(b & 0x0F)
	var v int
	if exp == 0 {
		v = mant<<4 + 8
	} else {
		v = (mant<<4 + 0x108) << (exp - 1)
	}
	if sign != 0 {
		return int16(v)
	}
	return int16(-v)
}

// Codec is PCMU or PCMA.
type Codec int

const (
	PCMU Codec = 0
	PCMA Codec = 8
)

// Encode converts linear samples to G.711 bytes.
func (c Codec) Encode(dst []byte, pcm []int16) []byte {
	for _, s := range pcm {
		if c == PCMA {
			dst = append(dst, EncodeAlaw(s))
		} else {
			dst = append(dst, EncodeUlaw(s))
		}
	}
	return dst
}

// Decode converts G.711 bytes to linear samples.
func (c Codec) Decode(dst []int16, payload []byte) []int16 {
	for _, b := range payload {
		if c == PCMA {
			dst = append(dst, DecodeAlaw(b))
		} else {
			dst = append(dst, DecodeUlaw(b))
		}
	}
	return dst
}
