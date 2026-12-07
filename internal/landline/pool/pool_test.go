package pool

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCapacityPerLineAndTotal(t *testing.T) {
	c := NewCapacity(3)
	r1, why := c.Acquire("a", 2)
	r2, _ := c.Acquire("a", 2)
	if r1 == nil || r2 == nil || why != "" {
		t.Fatal("first two calls on line a must fit")
	}
	if r, why := c.Acquire("a", 2); r != nil || why != LineFull {
		t.Fatalf("third call on line a: got %v %q, want line_full", r != nil, why)
	}
	r3, _ := c.Acquire("b", 5)
	if r3 == nil {
		t.Fatal("line b first call must fit")
	}
	if r, why := c.Acquire("b", 5); r != nil || why != ServerFull {
		t.Fatalf("server total 3 reached: got %v %q", r != nil, why)
	}
	r1()
	r1() // idempotent
	if c.InUse("a") != 1 || c.InUse("") != 2 {
		t.Fatalf("after release: a=%d total=%d", c.InUse("a"), c.InUse(""))
	}
	r2()
	r3()
	if c.InUse("") != 0 {
		t.Fatalf("all released, total=%d", c.InUse(""))
	}
}

func TestCapacityConcurrent(t *testing.T) {
	c := NewCapacity(10)
	var got, peak atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, _ := c.Acquire("line", 4)
			if rel == nil {
				return
			}
			n := got.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			got.Add(-1)
			rel()
		}()
	}
	wg.Wait()
	if peak.Load() > 4 {
		t.Fatalf("line max 4 exceeded: peak %d", peak.Load())
	}
	if c.InUse("") != 0 {
		t.Fatalf("leaked slots: %d", c.InUse(""))
	}
}

func TestOutcomeForSIP(t *testing.T) {
	for code, want := range map[int]string{486: "busy", 600: "busy", 408: "no_answer", 480: "no_answer", 487: "no_answer",
		404: "invalid_number", 484: "invalid_number", 403: "rejected", 503: "failed", 500: "failed"} {
		if got := OutcomeForSIP(code); got != want {
			t.Errorf("%d: got %s want %s", code, got, want)
		}
	}
}

func TestNumbers(t *testing.T) {
	for in, want := range map[string]string{
		"0769652770": "+94769652770", "94769652770": "+94769652770", "+94769652770": "+94769652770",
		"0094769652770": "+94769652770", "+94 76 965 2770": "+94769652770", "1234": "1234", "": "", "+447700900123": "+447700900123",
	} {
		if got := NormalizeCaller(in); got != want {
			t.Errorf("NormalizeCaller(%q)=%q want %q", in, got, want)
		}
	}
	if !IsSriLankan("+94769652770") || IsSriLankan("+447700900123") || IsSriLankan("0769652770") || IsSriLankan("+9476965277") {
		t.Fatal("IsSriLankan")
	}
}

func TestWatch(t *testing.T) {
	never := make(chan struct{})
	fresh := func() time.Duration { return 0 }
	var hung atomic.Int32
	hang := func() { hung.Add(1) }

	done := make(chan struct{})
	close(done)
	if r := Watch(done, func() string { return "remote_bye" }, nil, never, time.Hour, time.Hour, fresh, hang, time.Millisecond); r != "remote_bye" || hung.Load() != 0 {
		t.Fatalf("remote end: %s hung=%d", r, hung.Load())
	}
	if r := Watch(never, nil, nil, never, 20*time.Millisecond, time.Hour, fresh, hang, time.Millisecond); r != "max_duration" {
		t.Fatalf("got %s", r)
	}
	stale := func() time.Duration { return time.Minute }
	if r := Watch(never, nil, nil, never, time.Hour, 30*time.Second, stale, hang, time.Millisecond); r != "media_lost" {
		t.Fatalf("got %s", r)
	}
	f := make(chan string, 1)
	f <- "ice_failed"
	if r := Watch(never, nil, f, never, time.Hour, time.Hour, fresh, hang, time.Millisecond); r != "ice_failed" {
		t.Fatalf("got %s", r)
	}
	stop := make(chan struct{})
	close(stop)
	if r := Watch(never, nil, nil, stop, time.Hour, time.Hour, fresh, hang, time.Millisecond); r != "hangup" {
		t.Fatalf("got %s", r)
	}
	if hung.Load() != 4 {
		t.Fatalf("hangup calls = %d, want 4", hung.Load())
	}
}
