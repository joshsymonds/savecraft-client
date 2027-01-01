package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// Encode the subset of the v46 save format needed for one persistent object.
func saveInt(n int) string       { return string(binary.LittleEndian.AppendUint32(nil, uint32(n))) }
func saveString(s string) string { return saveInt(len(s)+1) + s + "\x00" }
func saveBlob(s string) string {
	return string(binary.LittleEndian.AppendUint64(nil, uint64(len(s)))) + s
}

func snapshotBody(class, instance, payload string, actor bool) *strings.Reader {
	kind, extra := 0, saveString("Owner")
	if actor {
		kind, extra = 1, strings.Repeat(saveInt(0), 12)
	}
	toc := saveInt(1) + saveInt(kind) + saveString("/Script/FactoryGame."+class) + saveString("Persistent_Level") + saveString(instance) + extra
	data := saveInt(1) + saveInt(46) + saveInt(0) + saveInt(len(payload)) + payload
	return strings.NewReader(saveBlob(saveInt(0) + saveInt(0) + saveBlob(toc) + saveBlob(data) + saveInt(0)))
}

// Legacy property tags include the value size, array index, type-specific
// metadata and a flag indicating whether a property GUID follows.
func saveProperty(name, kind, meta, value string) string {
	return saveString(name) + saveString(kind) + saveInt(len(value)) + saveInt(0) + meta + "\x00" + value
}

func saveStruct(name, kind, value string) string {
	return saveProperty(name, "StructProperty", saveString(kind)+strings.Repeat("\x00", 16), value)
}

func arrayPayload(field, array string) string {
	return saveProperty(field, "ArrayProperty", saveString("StructProperty"), array) + saveString("None") + saveInt(0)
}

func markerPayload(count int) string {
	var loc string
	for _, axis := range []string{"X", "Y", "Z"} {
		loc += saveProperty(axis, "DoubleProperty", "", strings.Repeat("\x00", 8))
	}
	location := saveStruct("Location", "MapMarkerLocation", loc+saveString("None"))
	var markers strings.Builder
	for i := 0; i < count; i++ {
		name := saveString(fmt.Sprintf("Station %03d", i))
		markers.WriteString(saveProperty("Name", "StrProperty", "", name))
		markers.WriteString(location + saveString("None"))
	}
	array := saveInt(count) + saveStruct("mMapMarkers", "MapMarker", markers.String())
	return strings.Repeat(saveInt(0), 3) + arrayPayload("mMapMarkers", array)
}

func TestIncompleteSnapshotCannotReplacePages(t *testing.T) {
	h := testHeader()
	h.SaveVersion = 46
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	if emitSnapshot(enc, h, snapshotBody("FGMapManager", "Map", markerPayload(400), true)) != 0 {
		t.Fatal(out.String())
	}
	var result struct {
		Type     string
		Sections map[string]json.RawMessage
	}
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	pages := 0
	for name := range result.Sections {
		if strings.HasPrefix(name, "geography:") {
			pages++
		}
	}
	if result.Type != "result" || pages < 2 || result.Sections["geography"] != nil {
		t.Fatalf("expected paged geography, got %d pages", pages)
	}
	// A truncated object and a complete property tag with an unreadable
	// array both leave the outer object framing intact.
	truncated := saveInt(8)
	for _, tc := range []struct {
		class, instance string
		actor           bool
		payload         string
	}{
		{"FGMapManager", "Map", true, truncated},
		{"FGInventoryComponent", "Container.StorageInventory", false, truncated},
		{"FGInventoryComponent", "Char_Player.inventory", false, truncated},
		{"FGInventoryComponent", "Machine.InputInventory", false, truncated},
		{"FGMapManager", "SkippedMarkers", true, strings.Repeat(saveInt(0), 3) + arrayPayload("mMapMarkers", saveInt(1))},
		{"FGInventoryComponent", "Skipped.StorageInventory", false, arrayPayload("mInventoryStacks", saveInt(1))},
	} {
		t.Run(tc.instance, func(t *testing.T) {
			out.Reset()
			code := emitSnapshot(enc, h, snapshotBody(tc.class, tc.instance, tc.payload, tc.actor))
			var msg struct {
				Type, ErrorType, Message string
				Sections                 json.RawMessage
			}
			if err := json.Unmarshal(out.Bytes(), &msg); err != nil {
				t.Fatal(err)
			}
			if code == 0 || msg.Type != "error" || msg.ErrorType != "corrupt_file" || msg.Sections != nil || !strings.Contains(msg.Message, tc.instance) {
				t.Fatalf("exit %d, type %q, sections present %t, message %q", code, msg.Type, msg.Sections != nil, msg.Message)
			}
		})
	}
}
