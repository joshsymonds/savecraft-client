package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// Read the one terminal NDJSON line, allowing progress messages before it.
func runLog(t *testing.T, log string) (int, map[string]any) {
	t.Helper()
	var out bytes.Buffer
	code := run(strings.NewReader(log), &out)
	var terminal map[string]any
	for line := range bytes.Lines(out.Bytes()) {
		if terminal != nil {
			t.Fatal("unexpected output after terminal message")
		}
		var msg map[string]any
		if err := json.Unmarshal(line, &msg); err != nil {
			t.Fatal(err)
		}
		if msg["type"] != "status" {
			terminal = msg
		}
	}
	if terminal == nil {
		t.Fatal("no terminal message")
	}
	return code, terminal
}

func TestUndecodableLogReportsParseError(t *testing.T) {
	for _, log := range []string{
		"", "unrelated text", "[UnityCrossThreadLogger]Client.SceneChange",
		`[UnityCrossThreadLogger]<== StartHook {`,
		"<== StartHook(test)\n{\n  \"Decks\":",
		`[UnityCrossThreadLogger]<== StartHook {invalid}`,
	} {
		code, msg := runLog(t, log)
		if code == 0 || msg["type"] != "error" || msg["errorType"] != "parse_error" ||
			msg["identity"] != nil || msg["sections"] != nil {
			t.Errorf("%q returned code %d, type %v, errorType %v", log, code, msg["type"], msg["errorType"])
		}
	}
}

func TestPlayerLogDeckSnapshotPresence(t *testing.T) {
	const hook = `[UnityCrossThreadLogger]<== StartHook `
	for _, tc := range []struct {
		name, log string
		count     any
	}{
		{"present", hook + `{"Decks":{"A":{}},"DeckSummaries":[{"DeckId":"A","Name":"Burn"}]}`, float64(1)},
		{"rotated", hook + `{"InventoryInfo":{"Gold":1}}`, nil},
		{"cleared", hook + `{"Decks":{}}`, float64(0)},
		{"valid before truncated", "<== RankGetCombinedRankInfo(test)\n" + `{"constructedClass":"Gold"}` + "\n" + hook + "{", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, msg := runLog(t, tc.log)
			if code != 0 || msg["type"] != "result" {
				t.Fatalf("exit %d, message %v", code, msg)
			}
			identity := msg["identity"].(map[string]any)
			extra := identity["extra"].(map[string]any)
			count, present := extra["deckCount"]
			if identity["gameId"] != "magic" || identity["saveName"] != "player" ||
				present != (tc.count != nil) || count != tc.count {
				t.Errorf("identity %v, want magic/player with deckCount %v", identity, tc.count)
			}
		})
	}
}

func TestBuildIdentity(t *testing.T) {
	tests := []struct {
		name            string
		gs              *GameState
		wantSaveName    string
		wantDisplayName string
	}{
		{
			name:            "screen name set",
			gs:              &GameState{DisplayName: "Veraticus#12345", PlayerID: "client-abc"},
			wantSaveName:    "player",
			wantDisplayName: "Veraticus#12345",
		},
		{
			name:            "only client id set",
			gs:              &GameState{DisplayName: "", PlayerID: "client-abc"},
			wantSaveName:    "player",
			wantDisplayName: "client-abc",
		},
		{
			name:            "neither set",
			gs:              &GameState{DisplayName: "", PlayerID: ""},
			wantSaveName:    "player",
			wantDisplayName: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			saveName, displayName := buildIdentity(tt.gs)
			if saveName != tt.wantSaveName {
				t.Errorf("saveName = %q, want %q", saveName, tt.wantSaveName)
			}
			if displayName != tt.wantDisplayName {
				t.Errorf("displayName = %q, want %q", displayName, tt.wantDisplayName)
			}
		})
	}
}
