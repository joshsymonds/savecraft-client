// Package loopback identifies local Windows TCP peers.
package loopback

import (
	"encoding/binary"
	"errors"
	"net/netip"
)

// Established is the Windows TCP state for a connected socket.
const Established = 5

// Walk visits loopback sockets in a Windows TCP owner table.
// GetExtendedTcpTable with TCP_TABLE_OWNER_PID_ALL returns a DWORD count
// followed by MIB_TCPROW_OWNER_PID or MIB_TCP6ROW_OWNER_PID records.
// Addresses and ports are in network order, state and PID in host order.
func Walk(table []byte, ipv6 bool, visit func(pid uint32, local, remote netip.AddrPort, state uint32)) error {
	const countSize = 4
	width := 24
	if ipv6 {
		width = 56
	}
	if len(table) < countSize || int64(binary.LittleEndian.Uint32(table))*int64(width) > int64(len(table)-countSize) {
		return errors.New("invalid TCP owner table")
	}
	count := binary.LittleEndian.Uint32(table)
	table = table[countSize:]
	for range count {
		row := table[:width]
		table = table[width:]
		var local, remote netip.AddrPort
		var state uint32
		if ipv6 {
			local = netip.AddrPortFrom(netip.AddrFrom16([16]byte(row)), binary.BigEndian.Uint16(row[20:]))
			remote = netip.AddrPortFrom(netip.AddrFrom16([16]byte(row[24:])), binary.BigEndian.Uint16(row[44:]))
			state = binary.LittleEndian.Uint32(row[48:])
		} else {
			local = netip.AddrPortFrom(netip.AddrFrom4([4]byte(row[4:])), binary.BigEndian.Uint16(row[8:]))
			remote = netip.AddrPortFrom(netip.AddrFrom4([4]byte(row[12:])), binary.BigEndian.Uint16(row[16:]))
			state = binary.LittleEndian.Uint32(row)
		}
		if local.Addr().IsLoopback() {
			visit(binary.LittleEndian.Uint32(row[width-4:]), local, remote, state)
		}
	}
	return nil
}

// PeerPID looks up the other end of this connection, not just its listener.
func PeerPID(table []byte, local, remote netip.AddrPort) uint32 {
	if !local.Addr().IsLoopback() || !remote.Addr().IsLoopback() {
		return 0
	}
	var pid uint32
	err := Walk(table, remote.Addr().Is6(), func(owner uint32, from, to netip.AddrPort, state uint32) {
		if from == remote && to == local && state == Established {
			pid = owner
		}
	})
	if err != nil {
		return 0
	}
	return pid
}
