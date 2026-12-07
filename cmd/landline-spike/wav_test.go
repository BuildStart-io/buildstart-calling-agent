package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteWAVHeader(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.wav")
	if err := writeWAV(p, 8000, []int16{1, -1, 300}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if len(b) != 44+6 || string(b[0:4]) != "RIFF" || string(b[8:16]) != "WAVEfmt " || string(b[36:40]) != "data" || b[24] != 0x40 || b[25] != 0x1f {
		t.Fatalf("bad header % x", b[:44])
	}
}
