package loopback

import (
	"errors"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

//nolint:gochecknoglobals // Reuse the lazy system DLL binding across tray polls.
var tcpTable = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetExtendedTcpTable")

// Table reads the Windows TCP owner table for one address family.
func Table(ipv6 bool) ([]byte, error) {
	family := windows.AF_INET
	if ipv6 {
		family = windows.AF_INET6
	}
	const tcpTableOwnerPIDAll = 5
	const initialSize = 16 << 10
	size := uint32(initialSize)
	for range 5 {
		buf := make([]byte, size)
		//nolint:errcheck,gosec // Synchronous call returns status directly and retains neither buffer nor size.
		status, _, _ := tcpTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)),
			0, uintptr(family), tcpTableOwnerPIDAll, 0)
		if status == 0 {
			return buf, nil
		}
		if status != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) || size < 4 || size > 64<<20 {
			return nil, fmt.Errorf("read TCP owner table: %w", windows.Errno(status))
		}
	}
	return nil, errors.New("TCP owner table kept growing")
}
