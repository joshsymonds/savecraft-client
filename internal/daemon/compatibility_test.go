package daemon

import (
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"google.golang.org/protobuf/proto"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

// These are uncompressed Message frames so other bindings can consume
// exactly the same examples without a WebSocket or daemon installation.
func TestDeliveryWireVectors(t *testing.T) {
	raw, err := os.ReadFile("../../proto/savecraft/v1/testdata/delivery.json")
	if err != nil {
		t.Fatal(err)
	}
	var frames map[string]string
	if err = json.Unmarshal(raw, &frames); err != nil {
		t.Fatal(err)
	}
	decode := func(name string) *pb.Message {
		t.Helper()
		b, err := hex.DecodeString(frames[name])
		if err != nil || len(b) == 0 {
			t.Fatalf("invalid frame %q", name)
		}
		var msg pb.Message
		if err = proto.Unmarshal(b, &msg); err != nil {
			t.Fatal(err)
		}
		return &msg
	}
	for _, name := range []string{"legacyEmpty", "legacyInventory", "clear"} {
		p := decode(name).GetPushSave()
		if !p.ParsedAt.IsValid() || p.ParsedAt.AsTime().UnixMilli() != 1700000000123 {
			t.Fatal("wrong parsed_at")
		}
		if p.GetGameId() != "d2r" || p.GetIdentity().GetDisplayName() != "新" || p.Summary != "Résumé" ||
			p.FileName != "A.d2s" {
			t.Fatalf("bad fields %v", p)
		}
		if name == "clear" {
			if p.GetPushId() != "attempt-1" || !p.GetSectionNamesComplete() || len(p.AllSectionNames) != 0 {
				t.Fatal(p)
			}
		} else if p.PushId != nil || p.SectionNamesComplete != nil {
			t.Fatal(p)
		}
		if name == "legacyInventory" {
			if len(p.Sections) != 1 || len(p.AllSectionNames) != 1 || p.AllSectionNames[0] != "inventory" ||
				p.Sections[0].Data == nil {
				t.Fatal(p)
			}
		} else if len(p.Sections)+len(p.AllSectionNames) != 0 {
			t.Fatal(p)
		}
	}
	for name, code := range map[string]pb.PushSaveError{
		"accepted": 0, "legacyAck": 0, "retry": pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE, "tooLarge": pb.PushSaveError_PUSH_SAVE_ERROR_TOO_LARGE,
		"conflict": pb.PushSaveError_PUSH_SAVE_ERROR_CONFLICT,
	} {
		a := decode(name).GetPushSaveResult()
		if a.GetGameId() != "d2r" || a.Error != code {
			t.Fatal(name, a)
		}
		if name == "legacyAck" {
			if a.PushId != nil {
				t.Fatalf("legacy ACK has a push ID: %v", a)
			}
		} else if a.GetPushId() != "attempt-1" {
			t.Fatal(name, a)
		}
		if code == 0 {
			if a.SaveUuid != "stored" || !a.SnapshotTimestamp.IsValid() ||
				a.SnapshotTimestamp.AsTime().UnixMilli() != 1700000000123 {
				t.Fatal(name, a)
			}
		} else if a.SaveUuid != "" || a.SnapshotTimestamp != nil {
			t.Fatalf("%s reported storage: %v", name, a)
		}
	}
}
