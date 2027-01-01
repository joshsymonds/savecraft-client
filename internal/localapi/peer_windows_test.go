package localapi

import (
	"net"
	"net/netip"
	"testing"

	"golang.org/x/sys/windows"
)

func TestProfilePeerOwnership(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	local := netip.MustParseAddrPort(client.LocalAddr().String())
	remote := netip.MustParseAddrPort(client.RemoteAddr().String())
	foreign, err := windows.CreateWellKnownSid(windows.WinNullSid)
	if err != nil {
		t.Fatal(err)
	}
	if !sameUserPeer(local, remote) || peerOwnedBy(local, remote, foreign) {
		t.Fatal("legacy read did not require matching Windows user")
	}
}
