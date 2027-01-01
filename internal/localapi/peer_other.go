//go:build !windows

package localapi

import "net/netip"

func sameUserPeer(_, _ netip.AddrPort) bool { return false }
