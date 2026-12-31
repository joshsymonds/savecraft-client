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
