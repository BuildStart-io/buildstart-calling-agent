package main

// End-to-end landline test against the real PBX and Gemini. Skipped unless LANDLINE_E2E=1. It never touches
// the production engine: run it as a separate process with the test extension, e.g.
//
//	LANDLINE_E2E=1 LANDLINE_EXTENSION=… LANDLINE_PASSWORD=… GEMINI_API_KEY=… LANDLINE_E2E_DIAL=+94XXXXXXXXX \
//	  ./server.test -test.run TestLandlineE2E -test.v
//
// It dials LANDLINE_E2E_DIAL from the line (default: the line's own number, so both legs run through this code:
// two Gemini agents talk to each other) and checks connection, two-way media, transcripts and the events.

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"wacalls/internal/landline/manager"
)

func TestLandlineE2E(t *testing.T) {
	if os.Getenv("LANDLINE_E2E") != "1" {
		t.Skip("set LANDLINE_E2E=1 (real PBX + Gemini)")
	}
	ext, pass := os.Getenv("LANDLINE_EXTENSION"), os.Getenv("LANDLINE_PASSWORD")
	dial := os.Getenv("LANDLINE_E2E_DIAL")
	if ext == "" || pass == "" || dial == "" || geminiAPIKeyForPlatform("global") == "" {
		t.Fatal("LANDLINE_EXTENSION, LANDLINE_PASSWORD, LANDLINE_E2E_DIAL and GEMINI_API_KEY are required")
	}
	maxSec := landlineEnvInt("LANDLINE_E2E_SECONDS", 40)
	stun := os.Getenv("LANDLINE_STUN")
	if stun == "" {
		stun = "stun:stun.l.google.com:19302"
	}
	const agentID = "66666666-6666-6666-6666-666666666666"
	const lineID = "77777777-7777-7777-7777-777777777777"
	snap := manager.Snapshot{Enabled: true,
		Settings: &manager.Settings{WSSURL: "wss://pbx01.cloudtelecom.lk:8089/ws", SIPDomain: "pbx01.cloudtelecom.lk", DialFormat: "plus",
			ICEServers: []manager.ICEServer{{URLs: manager.StringList{stun}}}, MaxCallMin: 60},
		Lines: []manager.Line{{ID: lineID, AgentID: agentID, Extension: ext, AuthUsername: ext, Password: pass, CallerID: "e2e",
			MaxCalls: 2, InboundEnabled: true, OutboundEnabled: true, Accepting: true, MaxCallSeconds: 3600}}}

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	srv := &server{log: log}
	ls := newLandlineService(srv, func(context.Context, manager.FetchRequest) (manager.Snapshot, error) { return snap, nil })
	ls.agentConfig = func(context.Context, string) (AgentConfigRow, error) {
		return AgentConfigRow{Platform: "global", VoiceEnabled: true, Timezone: "Asia/Colombo", VoiceModel: "Aoede",
			GreetingMessage: "ආයුබෝවන්! මම BuildStart පරීක්ෂණ සහායිකාව. ඔබට කොහොමද උදව් කරන්න පුළුවන්?",
			BusinessPrompt:  "You are a friendly receptionist for a test business called BuildStart. Keep answers short. Speak Sinhala unless the other person speaks English. Ask one short question back each time."}, nil
	}
	var mu sync.Mutex
	events := map[string][]map[string]any{}
	ls.emit = func(_, _, _, ev string, data any) {
		b, _ := json.Marshal(data)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		events[ev] = append(events[ev], m)
		mu.Unlock()
		t.Logf("event %s: %s", ev, truncateForLog(string(b), 600))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go ls.mgr.Run(ctx)

	deadline := time.Now().Add(20 * time.Second)
	for {
		_, _, views := ls.mgr.Views()
		if len(views) == 1 && views[0].Status == "registered" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("line did not register: %+v", views)
		}
		time.Sleep(200 * time.Millisecond)
	}
	line, settings, ua, err := ls.mgr.ForAgent(agentID)
	if err != nil {
		t.Fatal(err)
	}
	callID, why, err := ls.dial(line, settings, ua, dial, landlineCallOptions{MaxCallSeconds: maxSec, ClientRef: "e2e-target",
		Greeting: "ආයුබෝවන්, මම BuildStart එකෙන් කතා කරන්නේ. ඔබට දැන් කතා කරන්න පුළුවන්ද?", Context: "Test call: ask how they are and whether they want a demo."})
	if err != nil {
		t.Fatalf("dial: %v %s", err, why)
	}
	t.Logf("dialled %s as %s", dial, callID)

	loop := os.Getenv("LANDLINE_E2E_LOOP") == "1" // dialling the line's own number: both legs run here
	want := 1
	if loop {
		want = 2
	}
	end := time.Now().Add(time.Duration(maxSec+60) * time.Second)
	for time.Now().Before(end) {
		mu.Lock()
		n := len(events["call.completed"]) + len(events["call.ended"]) + len(events["call.missed"])
		mu.Unlock()
		if n >= want {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	time.Sleep(2 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if len(events["call.completed"]) < want {
		t.Fatalf("want %d call.completed, got events %v", want, keysOf(events))
	}
	for _, ev := range events["call.completed"] {
		ms, _ := ev["media_stats"].(map[string]any)
		in, _ := ms["packets_in"].(float64)
		out, _ := ms["packets_out"].(float64)
		tr, _ := ev["transcripts"].([]any)
		t.Logf("%s %s: duration %v s, end %v, packets in/out %v/%v, codec %v, turns %d", ev["direction"], ev["call_id"], ev["duration_seconds"], ev["end_reason"], in, out, ms["codec"], len(tr))
		for _, x := range tr {
			m := x.(map[string]any)
			t.Logf("    %s: %s", m["role"], m["text"])
		}
		if ev["channel"] != "landline" || in < 500 || out < 500 {
			t.Errorf("media not flowing both ways: %+v", ms)
		}
		roles := map[string]bool{}
		for _, x := range tr {
			roles[x.(map[string]any)["role"].(string)] = true
		}
		if loop && (!roles["user"] || !roles["assistant"]) {
			t.Errorf("%s: expected both sides in the transcript, got %v", ev["direction"], roles)
		}
	}
}

func keysOf(m map[string][]map[string]any) []string {
	var out []string
	for k, v := range m {
		out = append(out, k+":"+string(rune('0'+len(v))))
	}
	return out
}

func truncateForLog(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
