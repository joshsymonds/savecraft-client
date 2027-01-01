package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"

	"github.com/joshsymonds/savecraft-client/internal/loopback"
)

type daemonSocket struct {
	local, remote netip.AddrPort
	state         uint32
}

const (
	tcpListen      = 2
	tcpEstablished = loopback.Established
)

func daemonSockets(table []byte, ipv6 bool, pid uint32) ([]daemonSocket, error) {
	var sockets []daemonSocket
	err := loopback.Walk(table, ipv6, func(owner uint32, local, remote netip.AddrPort, state uint32) {
		if owner == pid {
			sockets = append(sockets, daemonSocket{local, remote, state})
		}
	})
	if err != nil {
		return nil, fmt.Errorf("parse daemon sockets: %w", err)
	}
	return sockets, nil
}

// The listener can change hands between discovery and connect. Verify the
// server side of this exact connection before HTTP writes any bytes. Use a
// single direct round trip, including for daemons predating profile headers.
func requestDaemonExit(ctx context.Context, addr netip.AddrPort, profile string, owned func(daemonSocket) bool) error {
	if !addr.Addr().IsLoopback() {
		return errors.New("expected loopback daemon")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr.String()+"/shutdown", nil)
	if err != nil {
		return fmt.Errorf("build shutdown request: %w", err)
	}
	req.Header.Set("X-Savecraft-Profile", profile)
	transport := http.Transport{DisableKeepAlives: true}
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "tcp", addr.String())
		if err != nil {
			return nil, fmt.Errorf("connect to daemon: %w", err)
		}
		peer, ok := conn.LocalAddr().(*net.TCPAddr)
		if !ok || !owned(daemonSocket{local: addr, remote: peer.AddrPort(), state: tcpEstablished}) {
			conn.Close()
			return nil, errors.New("cannot verify daemon connection")
		}
		return conn, nil
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return fmt.Errorf("request daemon shutdown: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("daemon shutdown HTTP %d", resp.StatusCode)
	}
	return nil
}
