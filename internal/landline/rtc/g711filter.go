package rtc

import "github.com/pion/interceptor"

// g711Filter drops incoming RTP packets that are not G.711 audio (PT 0 or 8) before Pion's track
// logic sees them. Asterisk sends comfort noise (PT 13) even when it was never negotiated. Pion then
// (a) refuses to announce the track at all if such a packet is the FIRST one (OnTrack never fires and
// the whole inbound stream is lost), and (b) returns a read error for each later one.
type g711Filter struct{ interceptor.NoOp }

type g711FilterFactory struct{}

func (g711FilterFactory) NewInterceptor(string) (interceptor.Interceptor, error) {
	return &g711Filter{}, nil
}

// BindRemoteStream wraps the reader so non-G.711 packets are skipped.
func (*g711Filter) BindRemoteStream(_ *interceptor.StreamInfo, reader interceptor.RTPReader) interceptor.RTPReader {
	return filterG711(reader)
}

func filterG711(reader interceptor.RTPReader) interceptor.RTPReader {
	return interceptor.RTPReaderFunc(func(b []byte, a interceptor.Attributes) (int, interceptor.Attributes, error) {
		for {
			n, attr, err := reader.Read(b, a)
			if err != nil || n < 2 {
				return n, attr, err
			}
			if pt := b[1] & 0x7f; pt == 0 || pt == 8 {
				return n, attr, nil
			}
		}
	})
}
