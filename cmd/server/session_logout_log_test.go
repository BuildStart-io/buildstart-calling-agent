package main

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types/events"
)

func TestLoggedOutIsLogged(t *testing.T) {
	var buf bytes.Buffer
	s := &Session{id: "s1", businessID: "agent-1", platform: "local", log: slog.New(slog.NewTextHandler(&buf, nil)),
		client: whatsmeow.NewClient(&store.Device{}, nil)}

	s.logLoggedOut(&events.LoggedOut{OnConnect: true, Reason: events.ConnectFailureMainDeviceGone})
	got := buf.String()
	for _, want := range []string{"level=WARN", `msg="whatsapp: number logged out"`, "business_id=agent-1", `source="refused at connect"`, "code=403", "primary device was logged out"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}

	buf.Reset()
	s.logLoggedOut(&events.LoggedOut{})
	if got := buf.String(); !strings.Contains(got, `source="stream error"`) || strings.Contains(got, "code=") {
		t.Fatalf("stream-error logout = %s", got)
	}
}
