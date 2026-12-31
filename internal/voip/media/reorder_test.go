package media

import (
	"fmt"
	"testing"
	"time"
)

// play pushes packets "seq@ms" and returns what came out, as "seq@ms".
func play(r *Reorder, in ...[2]int) (out []string) {
	t0 := time.Unix(1000, 0)
	note := func(ps [][]byte, ms int) {
		for _, p := range ps {
			out = append(out, fmt.Sprintf("%s@%d", p, ms))
		}
	}
	expire := func(until int) {
		for {
			d, waiting := r.Deadline()
			if !waiting || int(d.Sub(t0).Milliseconds()) > until {
				return
			}
			note(r.Expire(d), int(d.Sub(t0).Milliseconds()))
		}
	}
	for _, p := range in {
		expire(p[1])
		note(r.Push(7, uint16(p[0]), fmt.Appendf(nil, "%d", uint16(p[0])), t0.Add(time.Duration(p[1])*time.Millisecond)), p[1])
	}
	expire(1 << 40)
	return out
}

func TestReorder(t *testing.T) {
	for name, c := range map[string]struct {
		in           [][2]int
		want         string
		late, missed int
	}{
		"a good line has no delay":            {[][2]int{{5, 0}, {6, 60}, {7, 120}, {8, 3000}}, "[5@0 6@60 7@120 8@3000]", 0, 0},
		"a late packet goes to its place":     {[][2]int{{5, 0}, {7, 120}, {8, 180}, {6, 500}, {9, 510}}, "[5@0 6@500 7@500 8@500 9@510]", 1, 0},
		"two gaps are filled one by one":      {[][2]int{{1, 0}, {3, 100}, {5, 200}, {4, 300}, {2, 400}, {6, 410}}, "[1@0 2@400 3@400 4@400 5@400 6@410]", 2, 0},
		"a lost packet is waited for once":    {[][2]int{{1, 0}, {3, 100}, {4, 160}, {5, 1000}}, "[1@0 3@900 4@900 5@1000]", 0, 1},
		"a packet after its time is left out": {[][2]int{{1, 0}, {3, 100}, {2, 950}, {4, 960}}, "[1@0 3@900 4@960]", 1, 1},
		"the same packet twice":               {[][2]int{{1, 0}, {1, 10}, {3, 50}, {3, 60}, {2, 70}}, "[1@0 2@70 3@70]", 2, 0},
		"the numbers start again at 0":        {[][2]int{{65534, 0}, {0, 60}, {65535, 90}, {1, 120}}, "[65534@0 65535@90 0@90 1@120]", 1, 0},
		"a new numbering doesn't wait":        {[][2]int{{5, 0}, {7, 50}, {9000, 60}, {9001, 70}}, "[5@0 7@60 9000@60 9001@70]", 0, 0},
		"a long dropout costs one wait":       {[][2]int{{1, 0}, {48, 3000}, {49, 3060}, {50, 4000}}, "[1@0 48@3800 49@3800 50@4000]", 0, 46},
	} {
		var r Reorder
		if got := fmt.Sprint(play(&r, c.in...)); got != c.want || r.Late != c.late || r.Missed != c.missed {
			t.Errorf("%s: got %s late %d missed %d, want %s late %d missed %d", name, got, r.Late, r.Missed, c.want, c.late, c.missed)
		}
	}
}

func TestReorderNewVoice(t *testing.T) {
	var r Reorder
	now := time.Now()
	r.Push(1, 10, []byte("a"), now)
	r.Push(1, 12, []byte("c"), now)
	if got := fmt.Sprintf("%s", r.Push(2, 11, []byte("x"), now)); got != "[c x]" {
		t.Fatal(got)
	}
}
