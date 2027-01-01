package main

import (
	"context"
	"encoding/binary"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestDaemonSockets(t *testing.T) {
	for _, ipv6 := range []bool{false, true} {
		width := 24
		host := "127.0.0.1"
		if ipv6 {
			width, host = 56, "::1"
		}
		table := make([]byte, 4+width*3)
		table[0] = 3
		for i := range 3 {
			row := table[4+i*width:]
			row[width-4] = 42
			if i == 1 {
				row[width-4]++ // another process
			}
			if ipv6 {
				row[15], row[39], row[48] = 1, 1, tcpEstablished
				binary.BigEndian.PutUint16(row[20:], 9183)
				binary.BigEndian.PutUint16(row[44:], 64000)
			} else {
				row[0], row[4], row[7], row[12], row[15] = tcpEstablished, 127, 1, 127, 1
				binary.BigEndian.PutUint16(row[8:], 9183)
				binary.BigEndian.PutUint16(row[16:], 64000)
			}
			if i == 2 {
				row[4] = 10 // non-loopback
			}
		}
		got, err := daemonSockets(table, ipv6, 42)
		ip := netip.MustParseAddr(host)
		want := daemonSocket{netip.AddrPortFrom(ip, 9183), netip.AddrPortFrom(ip, 64000), tcpEstablished}
		if err != nil || !slices.Equal(got, []daemonSocket{want}) {
			t.Fatalf("sockets = %v, %v, want %v", got, err, want)
		}
		for _, invalid := range [][]byte{nil, table[:3], table[:len(table)-1], {255, 255, 255, 255}} {
			if _, err := daemonSockets(invalid, ipv6, 42); err == nil {
				t.Fatal("accepted truncated owner table")
			}
		}
	}
}

func TestDaemonShutdownVerifiesConnectionBeforePost(t *testing.T) {
	var calls atomic.Int32
	var redirect atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/shutdown" || r.Method != http.MethodPost ||
			r.Header.Get("X-Savecraft-Profile") != "fixture" {
			t.Error("unexpected shutdown request")
		}
		if redirect.Load() {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		}
	}))
	defer srv.Close()
	addr := netip.MustParseAddrPort(srv.Listener.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	deny := func(daemonSocket) bool { return false }
	if err := requestDaemonExit(ctx, addr, "fixture", deny); err == nil || calls.Load() != 0 {
		t.Fatal("unverified listener received shutdown or was accepted")
	}
	own := func(peer daemonSocket) bool {
		return peer.local == addr && peer.remote.Addr() == addr.Addr() && peer.remote.Port() != 0 &&
			peer.remote.Port() != addr.Port() && peer.state == tcpEstablished
	}
	if err := requestDaemonExit(ctx, addr, "fixture", own); err != nil || calls.Load() != 1 {
		t.Fatalf("verified shutdown: %v, calls %d", err, calls.Load())
	}
	redirect.Store(true)
	if err := requestDaemonExit(ctx, addr, "fixture", own); err == nil || calls.Load() != 2 {
		t.Fatal("followed or accepted redirect")
	}
}
