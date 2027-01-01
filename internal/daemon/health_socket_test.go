package daemon

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

func TestHealthAuthenticatedSocket(t *testing.T) {
	var dials atomic.Int32
	frames := make(chan []byte, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer synthetic" || dials.Add(1) == 1 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		for {
			_, data, readErr := conn.Read(req.Context())
			if readErr != nil {
				return
			}
			select {
			case frames <- data:
			case <-req.Context().Done():
				return
			}
		}
	}))
	defer server.Close()
	client := wsconn.New(
		"ws"+strings.TrimPrefix(server.URL, "http"),
		"synthetic",
		wsconn.WithReconnect(time.Millisecond, time.Millisecond),
	)
	d := New(Config{}, nil, nil, nil, client, nil, nil, nil)
	d.startSocket(t.Context())
	defer client.Close()
	receive := func() *pb.SourceHeartbeat {
		t.Helper()
		select {
		case <-client.Connected():
		case <-time.After(3 * time.Second):
			t.Fatal("connection timeout")
		}
		d.sendHeartbeat(t.Context())
		select {
		case data := <-frames:
			msg, err := decodeProto(data)
			if err != nil || msg.GetSourceHeartbeat() == nil {
				t.Fatalf("heartbeat %v %v", msg, err)
			}
			return msg.GetSourceHeartbeat()
		case <-time.After(3 * time.Second):
			t.Fatal("heartbeat timeout")
		}
		return nil
	}
	first := receive().Health
	assertOutcome(t, first, pb.HealthCategory_HEALTH_CATEGORY_CONNECT, 1, 1)
	client.ForceReconnect()
	if receive().Health != nil {
		t.Fatal("reconnect bypassed rate limit")
	}
	next := d.healthReport(time.Now().Add(time.Minute))
	assertOutcome(t, next, pb.HealthCategory_HEALTH_CATEGORY_CONNECT, 2, 1)
	if first.GetReconnectsTotal() != 0 || next.GetReconnectsTotal() != 1 ||
		!bytes.Equal(first.ResetMarker, next.ResetMarker) {
		t.Fatal(first, next)
	}
}
