package localapi

import (
	"net/netip"

	"golang.org/x/sys/windows"

	"github.com/joshsymonds/savecraft-client/internal/loopback"
)

// Older builds cannot echo a profile. Require the exact connected peer to
// belong to this Windows user before exchanging pairing or diagnostic data.
func sameUserPeer(local, remote netip.AddrPort) bool {
	self, err := windows.GetCurrentProcessToken().GetTokenUser()
	return err == nil && peerOwnedBy(local, remote, self.User.Sid)
}

func peerOwnedBy(local, remote netip.AddrPort, user *windows.SID) bool {
	table, err := loopback.Table(remote.Addr().Is6())
	if err != nil {
		return false
	}
	pid := loopback.PeerPID(table, local, remote)
	if pid == 0 {
		return false
	}
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(process) //nolint:errcheck // Read-only process handle.
	var token windows.Token
	if err = windows.OpenProcessToken(process, windows.TOKEN_QUERY, &token); err != nil {
		return false
	}
	defer token.Close() //nolint:errcheck // Read-only token.
	owner, err := token.GetTokenUser()
	if err != nil {
		return false
	}
	return owner.User.Sid.Equals(user)
}
