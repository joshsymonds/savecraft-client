package loopback

import (
	"encoding/binary"
	"net/netip"
	"testing"
)

func TestPeerPID(t *testing.T) {
	const width = 24
	table := make([]byte, 4+3*width)
	table[0] = 3
	for i, ports := range [][2]uint16{{9182, 64000}, {64000, 9182}, {9182, 64001}} {
		row := table[4+i*width:]
		row[0], row[4], row[7], row[12], row[15] = Established, 127, 1, 127, 1
		binary.BigEndian.PutUint16(row[8:], ports[0])
		binary.BigEndian.PutUint16(row[16:], ports[1])
		row[20] = byte(i + 1)
	}
	client := netip.MustParseAddrPort("127.0.0.1:64000")
	server := netip.MustParseAddrPort("127.0.0.1:9182")
	if PeerPID(table, client, server) != 1 || PeerPID(table, server, client) != 2 {
		t.Fatal("did not match the exact opposite endpoint")
	}
	table[4] = 2 // listener
	if PeerPID(table, client, server) != 0 || PeerPID(table[:len(table)-1], server, client) != 0 {
		t.Fatal("accepted a listener, unrelated connection or malformed table")
	}
}
