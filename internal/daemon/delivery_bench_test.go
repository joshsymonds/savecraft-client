package daemon

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

// Echo correlation when available so the same cases run against legacy bindings.
func confirmDelivery(tb testing.TB, d *Daemon, ws *fakeWSClient, n int) *pb.PushSave {
	tb.Helper()
	push := ws.sentProto("pushSave", n).GetPushSave()
	if push == nil {
		tb.Fatalf("missing push %d", n+1)
		return nil
	}
	confirmPush(tb, d, push)
	return push
}

func confirmPush(tb testing.TB, d *Daemon, push *pb.PushSave) {
	tb.Helper()
	ack := &pb.PushSaveResult{GameId: push.GameId, SaveUuid: "stored", SnapshotTimestamp: push.ParsedAt}
	p, a := push.ProtoReflect(), ack.ProtoReflect()
	if field := p.Descriptor().Fields().ByName("push_id"); field != nil {
		a.Set(a.Descriptor().Fields().ByName("push_id"), p.Get(field))
	}
	d.handlePushSaveResult(tb.Context(), ack)
}

type slotRunner struct {
	calls  int
	shared bool
}

func (r *slotRunner) Run(_ context.Context, _ string, name string, data []byte, _ func(string)) (*GameState, error) {
	r.calls++
	s := newD2RState()
	if !r.shared {
		s.Identity.SaveName = name
	}
	s.Summary = string(data)
	s.Sections["overview"] = Section{Data: jsontext.Value(fmt.Sprintf(`{"value":%q}`, data))}
	return s, nil
}

func reconnectFixture(tb testing.TB, wrap ...func(*fakeFS) FS) (*Daemon, *fakeFS, *slotRunner, *fakeWSClient) {
	tb.Helper()
	fsys := d2rFS()
	const dir = "/saves/d2r"
	fsys.dirs[dir] = nil
	for i := range 100 {
		name := fmt.Sprintf("save%02d.d2s", i)
		fsys.dirs[dir] = append(fsys.dirs[dir], name)
		fsys.files[filepath.Join(dir, name)] = []byte("A")
	}
	runner := &slotRunner{}
	ws := newFakeWSClient()
	ws.isConnected = true
	var source FS = fsys
	if len(wrap) > 0 {
		source = wrap[0](fsys)
	}
	d := New(d2rConfig(), source, newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
	d.handleSourceLinked(tb.Context(), "")
	d.scanGame(tb.Context(), "d2r", d.cfg.Games["d2r"], false)
	for _, data := range ws.sent {
		msg, err := decodeProto(data)
		if err != nil {
			tb.Fatal(err)
		}
		if push := msg.GetPushSave(); push != nil {
			confirmPush(tb, d, push)
		}
	}
	if len(d.lastPushedSectionHashes) != 100 || len(d.pending) != 0 {
		tb.Fatal("expected 100 confirmed saves")
	}
	ws.sent = nil
	fsys.readFileCount = 0
	runner.calls = 0
	return d, fsys, runner, ws
}

func BenchmarkDeliveryReconnect(b *testing.B) {
	benchmarkWarmReconnect(b)
}

// Count loader transactions separately from save parses. This uses the real
// manager, signature verification and disk cache with a synthetic loader.
func benchmarkWarmReconnect(b *testing.B, wrap ...func(*fakeFS) FS) {
	b.Helper()
	d, fsys, runner, ws := reconnectFixture(b, wrap...)
	mgr, _, reg, _ := signedUpdates(b, "d2r")
	if err := mgr.EnsurePlugin(b.Context(), "d2r"); err != nil {
		b.Fatal(err)
	}
	d.plugins = mgr
	d.hasAnnounced = true
	reg.loads = 0
	b.ReportAllocs()
	for b.Loop() {
		d.announceOnline(b.Context())
		d.handleSourceLinked(b.Context(), "")
		ws.sent = ws.sent[:0]
	}
	b.ReportMetric(float64(reg.loads)/float64(b.N), "loads/op")
	b.ReportMetric(float64(fsys.readFileCount)/float64(b.N), "reads/op")
	b.ReportMetric(float64(runner.calls)/float64(b.N), "parses/op")
}

// Gate the first read of each warm inventory until the control is queued.
// The remaining reads run concurrently with command processing.
type controlFS struct {
	*fakeFS
	start, release, finish chan struct{}
}

func (f *controlFS) ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error {
	switch filepath.Base(path) {
	case "save00.d2s":
		select {
		case f.start <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-f.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	case "save99.d2s":
		select {
		case f.finish <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f.fakeFS.ReadSave(ctx, path, dst, allowed)
}

type controlSocket struct {
	*fakeWSClient
	ctx    context.Context
	frames chan []byte
}

func (s *controlSocket) Send(data []byte) error {
	select {
	case s.frames <- slices.Clone(data):
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func BenchmarkDeliveryControlDelay(b *testing.B) {
	d, files, runner, ws := reconnectFixture(b)
	ctx, cancel := context.WithCancel(b.Context())
	fs := &controlFS{files, make(chan struct{}), make(chan struct{}), make(chan struct{})}
	socket := &controlSocket{ws, ctx, make(chan []byte, 8)}
	d.fs, d.ws, d.hasAnnounced = fs, socket, true
	ws.manualConnect = true
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			b.Error(err)
		}
		if runner.calls != 0 {
			b.Errorf("warm inventory reparsed %d saves", runner.calls)
		}
	}()
	watchdog := time.NewTimer(5 * time.Second)
	defer watchdog.Stop()
	wait := func(ch <-chan struct{}) {
		select {
		case <-ch:
		case <-watchdog.C:
			b.Fatal("inventory timed out")
		}
	}
	i := 0
	for b.Loop() {
		b.StopTimer()
		watchdog.Reset(5 * time.Second)
		path := fmt.Sprintf("/fixture/request-%d", i)
		i++
		cmd, err := proto.Marshal(
			&pb.Message{Payload: &pb.Message_TestPath{TestPath: &pb.TestPath{GameId: "d2r", Path: path}}},
		)
		if err != nil {
			b.Fatal(err)
		}
		ws.signalConnected()
		wait(fs.start)
		// A heartbeat can queue while the previous inventory finishes.
		for {
			select {
			case data := <-socket.frames:
				msg, err := decodeProto(data)
				if err != nil {
					b.Fatal(err)
				}
				if msg.GetSourceHeartbeat() != nil {
					continue
				}
				if msg.GetSourceOnline() == nil {
					b.Fatalf("expected SourceOnline, got %T", msg.Payload)
				}
			case <-watchdog.C:
				b.Fatal("missing announcement")
			}
			break
		}
		b.StartTimer()
		ws.receive(cmd)
		fs.release <- struct{}{}
		for {
			select {
			case data := <-socket.frames:
				b.StopTimer()
				msg, err := decodeProto(data)
				if err != nil {
					b.Fatal(err)
				}
				if result := msg.GetTestPathResult(); result != nil && result.Path == path && result.GameId == "d2r" {
					wait(fs.finish)
					break
				}
				b.StartTimer()
				continue
			case <-watchdog.C:
				b.Fatal("control timed out")
			}
			break
		}
		b.StartTimer()
	}
}

func BenchmarkDeliveryCompare(b *testing.B) {
	benchmarkDeliveryCompare(b, false)
}

func BenchmarkDeliveryCompareMixed(b *testing.B) {
	benchmarkDeliveryCompare(b, true)
}

func benchmarkDeliveryCompare(b *testing.B, mixed bool) {
	b.Helper()
	ws := newFakeWSClient()
	ws.isConnected = true
	runner := d2rRunner()
	d := New(d2rConfig(), d2rFS(), newFakeWatcher(), runner, ws, &fakePluginManager{}, nil, testLogger())
	state := newD2RState()
	state.Sections["inventory"] = Section{
		Data: jsontext.Value(`{"items":[` + strings.Repeat(`{"id":123,"count":4},`, 9999) + `{"id":124,"count":4}]}`),
	}
	const path = "/saves/d2r/A.d2s"
	runner.results["d2r"] = state
	d.parseAndPush(b.Context(), "d2r", path, "A.d2s", []byte("first"), true)
	confirmDelivery(b, d, ws, 0)
	// Even when the output stays identical, each raw edit needs a fresh
	// authoritative push. Include the write and a matching storage receipt,
	// excluding only the fixture's large wire decode.
	ws.sent = nil
	i := 0
	overview := state.Sections["overview"]
	levels := []jsontext.Value{jsontext.Value(`{"level":90}`), overview.Data}
	inventory := d.convertedSections["inventory"].section
	conversions := 0
	b.ReportAllocs()
	for b.Loop() {
		if mixed {
			overview.Data = levels[i%2]
			state.Sections["overview"] = overview
		}
		runner.calls = runner.calls[:0]
		ws.sent = ws.sent[:0]
		d.parseAndPush(b.Context(), "d2r", path, "A.d2s", []byte(fmt.Sprint(i)), true)
		pending := d.pending[gamePath{"d2r", path}]
		if len(ws.sent) != 1 || pending == nil || pending.id == "" {
			b.Fatal("edit did not send a new attempt")
		}
		if next := d.convertedSections["inventory"].section; next != inventory {
			conversions++
			inventory = next
		}
		id := pending.id
		d.handlePushSaveResult(b.Context(), &pb.PushSaveResult{
			GameId:            "d2r",
			PushId:            &id,
			SaveUuid:          "stored",
			SnapshotTimestamp: timestamppb.New(time.UnixMilli(pending.millis)),
		})
		i++
	}
	b.ReportMetric(float64(conversions)/float64(b.N), "inventory-conversions/op")
	p := ws.sentProto("pushSave", 0).GetPushSave()
	if len(p.GetSections()) != len(state.Sections) || d.pending[gamePath{"d2r", path}] != nil {
		b.Fatal("incomplete or unconfirmed edit")
	}
}

func BenchmarkDeliveryConnectedHeartbeat(b *testing.B) {
	ctx, cancel := context.WithCancel(b.Context())
	type receipt struct {
		frame []byte
		err   error
	}
	received := make(chan receipt, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			select {
			case received <- receipt{err: err}:
			case <-ctx.Done():
			}
			return
		}
		defer conn.CloseNow()
		for {
			kind, frame, readErr := conn.Read(ctx)
			if readErr == nil && (kind != websocket.MessageBinary || len(frame) == 0) {
				readErr = fmt.Errorf("unexpected heartbeat frame type %v, length %d", kind, len(frame))
			}
			select {
			case received <- receipt{frame, readErr}:
			case <-ctx.Done():
				return
			}
			if readErr != nil {
				return
			}
		}
	}))
	defer srv.Close()
	client := wsconn.New("ws"+strings.TrimPrefix(srv.URL, "http"), "test")
	client.Start(ctx)
	defer client.Close()
	defer cancel()
	watchdog := time.NewTimer(5 * time.Second)
	defer watchdog.Stop()
	select {
	case <-client.Connected():
	case got := <-received:
		b.Fatal(got.err)
	case <-watchdog.C:
		b.Fatal("connection timeout")
	}
	d := New(d2rConfig(), d2rFS(), newFakeWatcher(), d2rRunner(), client, &fakePluginManager{}, nil, testLogger())
	// Compare the identical heartbeats in the loop and decode once outside
	// timing to keep receiver decompression out of the allocation measurement.
	var heartbeat []byte
	b.ReportAllocs()
	for b.Loop() {
		if err := d.sendMessageReturningError(
			b.Context(),
			&pb.Message{Payload: &pb.Message_SourceHeartbeat{SourceHeartbeat: &pb.SourceHeartbeat{}}},
		); err != nil {
			b.Fatal(err)
		}
		watchdog.Reset(5 * time.Second)
		select {
		case got := <-received:
			if got.err != nil {
				b.Fatal(got.err)
			}
			if heartbeat != nil && !bytes.Equal(heartbeat, got.frame) {
				b.Fatal("heartbeat changed")
			}
			heartbeat = got.frame
		case <-watchdog.C:
			b.Fatal("heartbeat not received")
		}
	}
	msg, err := decodeProto(heartbeat)
	if err != nil {
		b.Fatal(err)
	}
	if msg.GetSourceHeartbeat() == nil {
		b.Fatalf("expected source heartbeat, got %T", msg.GetPayload())
	}
}
