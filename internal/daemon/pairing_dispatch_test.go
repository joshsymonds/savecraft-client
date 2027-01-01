package daemon

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

func TestPairingResponseBeforeConnected(t *testing.T) {
	// A previously linked source must first retire its stale account state.
	checkPairingDispatch(
		t,
		pairingScenario{previouslyLinked: true, staleFrame: true, wantOffer: true},
		"pending",
		"123456",
	)
}

func TestPairingReconnectDispatch(t *testing.T) {
	t.Run("code retired before commit", func(t *testing.T) {
		checkPairingDispatch(t, pairingScenario{retiredBeforeCommit: true}, "linked")
	})
	t.Run("confirmation retired before commit", func(t *testing.T) {
		checkPairingDispatch(t, pairingScenario{retiredBeforeCommit: true, wantOffer: true}, "123456")
	})
	t.Run("late Connected", func(t *testing.T) {
		checkPairingDispatch(t, pairingScenario{}, "linked")
	})
	t.Run("obsolete code", func(t *testing.T) {
		checkPairingDispatch(t, pairingScenario{staleFrame: true}, "linked")
	})
	t.Run("obsolete confirmation", func(t *testing.T) {
		checkPairingDispatch(t, pairingScenario{staleFrame: true, wantOffer: true}, "123456")
	})
}

// The first check observes the original socket. Before the caller can
// commit its decoded command, the transport replaces that socket.
type retiringPairingSocket struct {
	*rotatingConnection
}

func (c retiringPairingSocket) Session() uint64 {
	original := c.generation
	c.generation = 2
	return original
}

func TestRequestUnlinkRetiredBeforeSend(t *testing.T) {
	conn := &rotatingConnection{newFakeWSClient(), 1}
	conn.isConnected = true
	d := New(Config{}, d2rFS(), newFakeWatcher(), d2rRunner(), conn, nil, nil, testLogger())
	d.handleSourceLinked(t.Context(), "original")
	// Replace the confirmed socket between authorization and transmission.
	d.ws = retiringPairingSocket{conn}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, _, err := d.RequestUnlink(ctx)
	if err == nil || conn.generation != 2 || countEventType(conn.fakeWSClient, "unlinkSource") != 0 {
		t.Fatalf("unlink crossed reconnect: session=%d events=%v err=%v", conn.generation, conn.sentEventTypes(), err)
	}
}

type pairingScenario struct {
	previouslyLinked, staleFrame, retiredBeforeCommit, wantOffer bool
}

func checkPairingDispatch(t *testing.T, scenario pairingScenario, callbacks ...string) {
	t.Helper()
	linked := &pb.Message{Payload: &pb.Message_SourceLinked{SourceLinked: &pb.SourceLinked{UserUuid: "synthetic"}}}
	offer := &pb.Message{Payload: &pb.Message_RefreshLinkCodeResult{RefreshLinkCodeResult: &pb.RefreshLinkCodeResult{
		LinkCode: "123456", ExpiresAt: timestamppb.New(time.Now().Add(time.Hour)),
	}}}
	stale, current := offer, linked
	if scenario.wantOffer {
		stale, current = linked, offer
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn := &rotatingConnection{newFakeWSClient(), 2}
	conn.isConnected = true
	conn.messages = make(chan wsconn.Frame)
	conn.connected = make(chan struct{})
	d := New(Config{}, d2rFS(), newFakeWatcher(), d2rRunner(), conn, nil, nil, testLogger())
	d.hasAnnounced = true
	api := localapi.NewServer("127.0.0.1:0", nil)
	if err := api.Start("1"); err != nil {
		t.Fatal(err)
	}
	defer api.Shutdown(t.Context())
	api.SetState(localapi.StateRunning)
	if scenario.previouslyLinked {
		conn.generation = 1
		d.handleSourceLinked(ctx, "previous")
		conn.generation = 2
		api.SetLinked()
	}
	var seen []string
	d.SetLinkCallbacks(LinkCallbacks{
		OnPending: func() {
			seen = append(seen, "pending")
			api.SetState(localapi.StateRunning)
		},
		OnLinked: func() {
			seen = append(seen, "linked")
			api.SetLinked()
		},
		OnLinkCode: func(code string, expires time.Time) {
			seen = append(seen, code)
			api.SetRegistered(code, "https://example.invalid/link/"+code, expires.Format(time.RFC3339))
		},
	})
	client := localapi.NewClient("http://" + api.Addr())
	if scenario.retiredBeforeCommit {
		// Start after decode, then observe the API before socket 2
		// has a chance to correct a stale publication.
		conn.generation = 1
		d.ws = retiringPairingSocket{conn}
		d.dispatchCommand(ctx, 1, stale)
		d.ws = conn
		if conn.generation != 2 {
			t.Fatal("socket did not turn over during dispatch")
		}
		boot, err := client.Boot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		link, status, err := client.Link(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(seen) != 0 || boot.Linked || boot.State != localapi.StateRunning ||
			status != http.StatusServiceUnavailable || link.LinkCode != "" || link.LinkURL != "" {
			t.Fatalf("retired response published: callbacks=%v boot=%+v /link=%d", seen, boot, status)
		}
	}
	loop, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- d.eventLoop(loop) }()
	send := func(session uint64, msg *pb.Message) {
		t.Helper()
		data, err := proto.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case conn.messages <- wsconn.Frame{Session: session, Data: data}:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if scenario.staleFrame {
		send(1, stale)
	}
	send(2, current)
	select {
	case conn.connected <- struct{}{}:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// Unbuffered send waits until the loop has handled Connected.
	send(1, linked)
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if n := countEventType(conn.fakeWSClient, "sourceOnline"); n != 1 {
		t.Fatalf("announcements = %d", n)
	}
	boot, err := client.Boot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	link, status, err := client.Link(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if current == linked {
		if !boot.Linked || boot.State != localapi.StateRunning || status != http.StatusNotFound ||
			link.LinkCode != "" ||
			link.LinkURL != "" {
			t.Fatal("fresh confirmation did not retire the offer")
		}
	} else if boot.Linked || boot.State != localapi.StateRegistered || status != http.StatusOK || link.LinkCode != "123456" || !link.ValidAt(time.Now()) {
		t.Fatal("fresh offer lost after reconnect")
	}
	if !slices.Equal(seen, callbacks) {
		t.Fatalf("callbacks = %v, want %v", seen, callbacks)
	}
}

// Helpers for tests that inject the current socket's response directly.
func (d *Daemon) handleSourceLinked(ctx context.Context, user string) {
	d.handlePairingCommand(ctx, d.socketSession(), &pb.Message{
		Payload: &pb.Message_SourceLinked{SourceLinked: &pb.SourceLinked{UserUuid: user}},
	})
}

func (d *Daemon) handleRefreshLinkCodeResult(ctx context.Context, result *pb.RefreshLinkCodeResult) {
	d.handlePairingCommand(ctx, d.socketSession(), &pb.Message{
		Payload: &pb.Message_RefreshLinkCodeResult{RefreshLinkCodeResult: result},
	})
}
