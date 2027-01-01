package main

import (
	"testing"
	"time"
)

func TestRingTimeIsFiveToEightSeconds(t *testing.T) {
	lo, hi := time.Hour, time.Duration(0)
	for range 5000 {
		d := ringTime()
		lo, hi = min(lo, d), max(hi, d)
	}
	if lo < 5*time.Second || hi > 8*time.Second || hi-lo < 2900*time.Millisecond {
		t.Fatalf("rings between %v and %v", lo, hi)
	}
}
