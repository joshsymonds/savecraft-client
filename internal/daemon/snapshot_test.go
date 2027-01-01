package daemon

import (
	"encoding/json"
	"encoding/json/jsontext"
	"reflect"
	"strings"
	"testing"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func splitUnicodeSections(size int) map[string]Section {
	sections := make(map[string]Section)
	for i, name := range []string{"a", "b"} {
		prefix := `{"n":1,"v":"<>&新` + "\u2028"
		suffix := `"}`
		pad := size/2 - len(prefix) - len(suffix) + i*(size%2)
		// The receiver counts 1.00 as 1 after decoding the protobuf number.
		raw := strings.Replace(prefix, ":1,", ":1.00,", 1) + strings.Repeat("a", pad) + suffix
		sections[name] = Section{Description: "description outside budget", Data: jsontext.Value(raw)}
	}
	return sections
}

func checkSnapshotSections(t *testing.T, p *pb.PushSave, want map[string]Section) {
	t.Helper()
	if !p.GetSectionNamesComplete() || len(p.Sections) != len(want) || len(p.AllSectionNames) != len(want) {
		t.Fatal("incomplete snapshot")
	}
	remaining := make(map[string]bool, len(want))
	for _, name := range p.AllSectionNames {
		if _, ok := want[name]; !ok || remaining[name] {
			t.Fatalf("unexpected or duplicate advertised section %q", name)
		}
		remaining[name] = true
	}
	for _, s := range p.Sections {
		expected := want[s.Name]
		var data map[string]any
		if !remaining[s.Name] || s.Description != expected.Description || json.Unmarshal(expected.Data, &data) != nil ||
			!reflect.DeepEqual(s.Data.AsMap(), data) {
			t.Fatalf("duplicate, unexpected or stale section %q", s.Name)
		}
		delete(remaining, s.Name)
	}
}

func TestMagicRotatedLogDeckMembership(t *testing.T) {
	const game = "magic"
	ws := newFakeWSClient()
	ws.isConnected = true
	cfg := Config{SourceID: "test-source", Games: map[string]GameConfig{
		game: {SavePath: "/saves/arena", FilePatterns: []string{"Player.log", "Player-prev.log"}, Enabled: true},
	}}
	runner := &fakeRunner{results: make(map[string]*GameState)}
	d := New(cfg, &fakeFS{}, newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
	scan := func(i int, extra map[string]any, sections map[string]Section) *pb.PushSave {
		t.Helper()
		runner.results[game] = &GameState{
			Identity: Identity{GameID: game, SaveName: "player", Extra: extra},
			Sections: sections,
		}
		d.parseAndPush(t.Context(), game, "/saves/arena/Player.log", "Player.log", []byte{byte(i)}, true)
		return confirmDelivery(t, d, ws, i)
	}

	full := map[string]Section{
		"deck:id:A":      {Data: jsontext.Value(`{"id":"A","name":"Burn"}`)},
		"player_summary": {Data: jsontext.Value(`{"decks":[{"name":"Burn","section":"deck:id:A"}]}`)},
	}
	checkSnapshotSections(t, scan(0, map[string]any{"deckCount": 1}, full), full)

	// A new Player.log can report inventory before Arena sends any decks.
	// Either a nonempty list or the complete flag would delete the stored deck.
	rotated := scan(1, nil, map[string]Section{
		"player_summary": {Data: jsontext.Value(`{"currencies":{"gold":1}}`)},
	})
	if rotated.GetSectionNamesComplete() || len(rotated.AllSectionNames) != 0 {
		t.Errorf("rotation advertised authoritative membership: %v", rotated)
	}
	if len(rotated.Sections) != 1 || rotated.Sections[0].Name != "player_summary" ||
		rotated.Sections[0].Data.Fields["currencies"].GetStructValue().GetFields()["gold"].GetNumberValue() != 1 {
		t.Errorf("missing inventory update: %v", rotated)
	}

	empty := map[string]Section{"player_summary": {Data: jsontext.Value(`{"decks":[]}`)}}
	checkSnapshotSections(t, scan(2, map[string]any{"deckCount": 0}, empty), empty)
}
