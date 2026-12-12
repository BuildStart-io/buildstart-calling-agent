package wanode

import (
	"strings"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
)

func TestDescribeHidesContent(t *testing.T) {
	got := Describe(&waBinary.Node{Tag: "ack", Attrs: waBinary.Attrs{"id": "1", "error": "433"}, Content: []waBinary.Node{
		{Tag: "token", Content: []byte("SECRET")}, {Tag: "key", Content: "SECRET"},
	}})
	if strings.Contains(got, "SECRET") || got != "<ack error=433 id=1>[<token>(6B)<key>(6 chars)]" {
		t.Fatalf("unexpected description: %s", got)
	}
}
