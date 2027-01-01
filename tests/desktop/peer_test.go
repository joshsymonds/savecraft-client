package desktop_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

const (
	token  = "synthetic-token-canary"
	source = "fe54b645-d802-46c0-bd0e-bfac38bdf8fc"
	code   = "731249"
)

type peer struct {
	*httptest.Server
	offline       atomic.Bool
	registrations atomic.Int32
	downloads     atomic.Int32
	clients       chan *websocket.Conn
}

func newPeer(t *testing.T, artifacts string) *peer {
	t.Helper()
	p := &peer{clients: make(chan *websocket.Conn, 1)}
	mux := http.NewServeMux()
	files := http.FileServer(http.Dir(artifacts))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/plugins/echo.wasm" {
			p.downloads.Add(1)
		}
		files.ServeHTTP(w, r)
	})
	mux.HandleFunc("/api/v1/verify", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("unexpected verification token")
			w.WriteHeader(http.StatusUnauthorized)
		}
	})
	mux.HandleFunc("/ws/register", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		_, data, err := c.Read(r.Context())
		var m pb.Message
		if err != nil || proto.Unmarshal(data, &m) != nil || m.GetRegister() == nil {
			t.Error("expected registration")
			return
		}
		p.registrations.Add(1)
		reply := &pb.RegisterResult{
			SourceToken:       token,
			SourceUuid:        source,
			LinkCode:          code,
			LinkCodeExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
		}
		if err := send(
			r.Context(),
			c,
			&pb.Message{Payload: &pb.Message_RegisterResult{RegisterResult: reply}},
		); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("/ws/daemon", func(w http.ResponseWriter, r *http.Request) {
		if p.offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("lost registration token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case p.clients <- c:
		case <-t.Context().Done():
			c.CloseNow()
		}
	})
	p.Server = httptest.NewTLSServer(mux)
	t.Cleanup(p.Close)
	return p
}

func send(ctx context.Context, c *websocket.Conn, m *pb.Message) error {
	data, err := proto.Marshal(m)
	if err != nil {
		return err
	}
	return c.Write(ctx, websocket.MessageBinary, data)
}

func (p *peer) accept(t *testing.T) *websocket.Conn {
	t.Helper()
	select {
	case c := <-p.clients:
		t.Cleanup(func() { c.CloseNow() })
		return c
	case <-time.After(30 * time.Second):
		t.Fatal("no authenticated connection")
	}
	return nil
}

// Daemon events are gzip protobuf. The standalone uninstall command sends
// uncompressed protobuf on the same endpoint.
func receive(t *testing.T, c *websocket.Conn, want string, match func(*pb.Message) bool) *pb.Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			t.Fatalf("waiting for %s: %v", want, err)
		}
		m := decode(t, data)
		if match(m) {
			return m
		}
	}
}

func decode(t *testing.T, data []byte) *pb.Message {
	t.Helper()
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		check(t, err)
		data, err = io.ReadAll(gz)
		check(t, err)
		check(t, gz.Close())
	}
	var m pb.Message
	check(t, proto.Unmarshal(data, &m))
	switch {
	case m.GetUnlinkSource() != nil:
		t.Fatal("unexpected unlink")
	case m.GetParseFailed() != nil:
		t.Fatal(m.GetParseFailed())
	case m.GetConfigResult() != nil && !m.GetConfigResult().GetResults()["echo"].GetSuccess():
		t.Fatal(m.GetConfigResult())
	}
	return &m
}

func (p *peer) connect(t *testing.T, version, dir string) *websocket.Conn {
	t.Helper()
	c := p.accept(t)
	online := receive(
		t,
		c,
		"SourceOnline",
		func(m *pb.Message) bool { return m.GetSourceOnline() != nil },
	).GetSourceOnline()
	if online.Version != version {
		t.Fatalf("running %s, want %s", online.Version, version)
	}
	check(
		t,
		send(
			t.Context(),
			c,
			&pb.Message{
				Payload: &pb.Message_SourceLinked{
					SourceLinked: &pb.SourceLinked{UserUuid: "67a03563-32fd-43a6-b9bd-ab9f79f64736"},
				},
			},
		),
	)
	cfg := &pb.ConfigUpdate{
		Games: map[string]*pb.GameConfig{"echo": {Enabled: true, SavePath: dir, FileExtensions: []string{".sav"}}},
	}
	check(t, send(t.Context(), c, &pb.Message{Payload: &pb.Message_ConfigUpdate{ConfigUpdate: cfg}}))
	return c
}

func (f *fixture) waitDelivery(t *testing.T, connected bool, outstanding int) {
	t.Helper()
	f.wait(t, "/status", func(httpStatus int, b []byte) bool {
		return httpStatus == http.StatusOK && deliveryMatches(b, connected, outstanding)
	})
}

func deliveryMatches(b []byte, connected bool, outstanding int) bool {
	var status struct {
		WSConnected *bool
		Delivery    *struct{ Pending, Retrying, Failed int }
	}
	return json.Unmarshal(b, &status) == nil && status.WSConnected != nil &&
		*status.WSConnected == connected && status.Delivery != nil &&
		status.Delivery.Pending+status.Delivery.Retrying == outstanding &&
		status.Delivery.Failed == 0
}

func (f *fixture) confirm(t *testing.T, c *websocket.Conn, content string) {
	t.Helper()
	push := receive(t, c, "PushSave", func(m *pb.Message) bool { return m.GetPushSave() != nil }).GetPushSave()
	f.waitDelivery(t, true, 1)
	acknowledge(t, c, push, content)

	// SourceLinked can retire the first attempt during a cached restart.
	// Keep answering new attempts while waiting for the current one to clear.
	frames := make(chan []byte)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer close(frames)
		for {
			_, data, err := c.Read(t.Context())
			if err != nil {
				return
			}
			select {
			case frames <- data:
			case <-done:
				return
			}
		}
	}()
	f.wait(t, "/status", func(status int, b []byte) bool {
		select {
		case data, ok := <-frames:
			if !ok {
				t.Fatal("disconnected before confirmation")
			}
			if next := decode(t, data).GetPushSave(); next != nil {
				acknowledge(t, c, next, content)
				return false
			}
		default:
		}
		return status == http.StatusOK && deliveryMatches(b, true, 0)
	})
}

func acknowledge(t *testing.T, c *websocket.Conn, push *pb.PushSave, content string) {
	t.Helper()
	if push.GameId != "echo" || push.Identity.GetName() != "slot" || len(push.Sections) != 1 ||
		push.Sections[0].Name != "content" || push.Sections[0].Data.GetFields()["text"].GetStringValue() != content {
		t.Fatalf("wrong snapshot for %q: %v", content, push)
	}
	if push.GetPushId() == "" {
		t.Fatal("missing delivery correlation")
	}
	result := &pb.PushSaveResult{
		GameId:            "echo",
		PushId:            push.PushId,
		SaveUuid:          "4733df7d-428b-4483-b4dc-119596ccf274",
		SnapshotTimestamp: push.ParsedAt,
	}
	check(t, send(t.Context(), c, &pb.Message{Payload: &pb.Message_PushSaveResult{PushSaveResult: result}}))
}
