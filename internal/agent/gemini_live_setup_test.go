package agent

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestLiveSetupPerModel(t *testing.T) {
	tools := []ToolDeclaration{
		{Name: "check_availability", Description: "Free slots", Parameters: json.RawMessage(`{"type":"object","properties":{"date":{"type":"string"}}}`)},
		{Name: "end_call"},
	}

	// 3.x keeps the exact previous setup.
	for _, m := range []string{"models/gemini-3.1-flash-live-preview", "models/gemini-2.5-flash-native-audio"} {
		if got := liveThinkingConfig(m); !reflect.DeepEqual(got, map[string]any{"thinkingBudget": 0}) {
			t.Fatalf("%s thinking = %v", m, got)
		}
		before, _ := json.Marshal(tools)
		after, _ := json.Marshal(liveFunctionDeclarations(m, tools))
		if string(before) != string(after) {
			t.Fatalf("%s tools changed:\n%s\n%s", m, before, after)
		}
	}

	// Gemini 4 Live: thinkingLevel MINIMAL, every tool BLOCKING, nothing else changed.
	for _, m := range []string{"models/gemini-4-live", "gemini-4-live", "models/Gemini-4-Live-Preview"} {
		if got := liveThinkingConfig(m); !reflect.DeepEqual(got, map[string]any{"thinkingLevel": "MINIMAL"}) {
			t.Fatalf("%s thinking = %v", m, got)
		}
		b, _ := json.Marshal(liveFunctionDeclarations(m, tools))
		var decls []map[string]any
		_ = json.Unmarshal(b, &decls)
		if len(decls) != 2 {
			t.Fatalf("want 2 decls, got %s", b)
		}
		for _, d := range decls {
			if d["behavior"] != "BLOCKING" {
				t.Fatalf("not blocking: %v", d)
			}
		}
		if decls[0]["description"] != "Free slots" || decls[0]["parameters"] == nil {
			t.Fatalf("lost fields: %v", decls[0])
		}
		if _, ok := decls[1]["parameters"]; ok {
			t.Fatalf("empty parameters must be omitted: %v", decls[1])
		}
	}
}
