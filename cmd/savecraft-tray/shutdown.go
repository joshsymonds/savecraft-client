package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
)

// GetExtendedTcpTable with TCP_TABLE_OWNER_PID_ALL returns a DWORD count
// followed by MIB_TCPROW_OWNER_PID or MIB_TCP6ROW_OWNER_PID records.
// Addresses and ports are in network order, state and PID in host order.
type daemonSocket struct {
	local, remote netip.AddrPort
	state         uint32
}

const (
	tcpListen      = 2
	tcpEstablished = 5
)

func daemonSockets(table []byte, ipv6 bool, pid uint32) ([]daemonSocket, error) {
	width := 24
	if ipv6 {
		width = 56
	}
	if len(table) < 4 || uint64(binary.LittleEndian.Uint32(table))*uint64(width) > uint64(len(table)-4) {
		return nil, errors.New("invalid TCP owner table")
	}
	var sockets []daemonSocket
	count := binary.LittleEndian.Uint32(table)
	table = table[4:]
	for range count {
		row := table[:width]
		table = table[width:]
		if binary.LittleEndian.Uint32(row[width-4:]) != pid {
			continue
		}
		var socket daemonSocket
		if ipv6 {
			socket.local = netip.AddrPortFrom(netip.AddrFrom16([16]byte(row)), binary.BigEndian.Uint16(row[20:]))
			socket.remote = netip.AddrPortFrom(netip.AddrFrom16([16]byte(row[24:])), binary.BigEndian.Uint16(row[44:]))
			socket.state = binary.LittleEndian.Uint32(row[48:])
		} else {
			socket.local = netip.AddrPortFrom(netip.AddrFrom4([4]byte(row[4:])), binary.BigEndian.Uint16(row[8:]))
			socket.remote = netip.AddrPortFrom(netip.AddrFrom4([4]byte(row[12:])), binary.BigEndian.Uint16(row[16:]))
			socket.state = binary.LittleEndian.Uint32(row)
		}
		if socket.local.Addr().IsLoopback() {
			sockets = append(sockets, socket)
		}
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
