package desktop_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestPairingResponses(t *testing.T) {
	for _, body := range []string{
		`{}`, `not JSON`,
		`{"error":"linked","linkCode":"ABC"}`,
		`{"error":"linked","linkUrl":"https://example.invalid/link/ABC"}`,
		`{"error":"linked","expiresAt":"2099-01-01T00:00:00Z"}`,
	} {
		if clearedLink(http.StatusNotFound, []byte(body)) {
			t.Errorf("accepted invalid cleared offer %s", body)
		}
	}
	if clearedLink(http.StatusServiceUnavailable, []byte(`{"error":"awaiting account confirmation"}`)) ||
		clearedLink(http.StatusOK, []byte(`{"linkCode":"other"}`)) ||
		!clearedLink(http.StatusNotFound, []byte(`{"error":"source was already registered"}`)) {
		t.Fatal("only the linked response clears the offer")
	}
}

func TestEscapedProfile(t *testing.T) {
	f := fixture{home: `C:\Temp\profile with spaces`}
	for _, msg := range []string{f.home, "safe"} {
		b, err := json.Marshal(map[string]any{"entries": []any{map[string]string{"msg": msg}}})
		check(t, err)
		if f.cleanLogs(b) != (msg == "safe") {
			t.Errorf("incorrect privacy verdict on %s", b)
		}
	}
}

// Model a restart where the first SourceLinked retires an in-flight ID.
// The aggregate outstanding count stays at one until the second receipt.
func TestReplacementReceipt(t *testing.T) {
	var confirmed atomic.Bool
	status := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if confirmed.Load() {
			_, _ = w.Write([]byte(`{"wsConnected":true,"delivery":{"pending":0}}`))
		} else {
			_, _ = w.Write([]byte(`{"wsConnected":true,"delivery":{"pending":1}}`))
		}
	}))
	defer status.Close()
	f := fixture{peer: newPeer(t, t.TempDir()), api: status.URL}
	c, _, err := websocket.Dial(t.Context(), "wss"+strings.TrimPrefix(f.URL, "https")+"/ws/daemon",
		&websocket.DialOptions{HTTPClient: f.Client(), HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	check(t, err)
	defer c.CloseNow()
	server := f.accept(t)
	data, err := structpb.NewStruct(map[string]any{"text": "slot"})
	check(t, err)
	for _, id := range []string{"retired", "current"} {
		push := &pb.PushSave{GameId: "echo", Identity: &pb.SaveIdentity{Name: "slot"}, PushId: proto.String(id),
			Sections: []*pb.GameSection{{Name: "content", Data: data}}}
		check(t, send(t.Context(), c, &pb.Message{Payload: &pb.Message_PushSave{PushSave: push}}))
	}
	go func() {
		for {
			_, b, readErr := c.Read(t.Context())
			if readErr != nil {
				return
			}
			var m pb.Message
			if proto.Unmarshal(b, &m) == nil && m.GetPushSaveResult().GetPushId() == "current" {
				confirmed.Store(true)
				return
			}
		}
	}()
	f.confirm(t, server, "slot")
	if !confirmed.Load() {
		t.Fatal("returned before the replacement receipt arrived")
	}
}
