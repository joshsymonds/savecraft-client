package daemon

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// PROCESS_MEMORY_COUNTERS. WorkingSetSize is already in bytes.
type processMemoryCounters struct {
	size, faults     uint32
	peak, workingSet uintptr
	quotaAndPagefile [6]uintptr
}

//nolint:gochecknoglobals // Reuse the lazy DLL binding across reports.
var processMemoryInfo = windows.NewLazySystemDLL("kernel32.dll").NewProc("K32GetProcessMemoryInfo")

func residentBytes() *uint64 {
	if processMemoryInfo.Find() != nil {
		return nil
	}
	var counters processMemoryCounters
	counters.size = uint32(unsafe.Sizeof(counters))
	//nolint:errcheck,gosec // BOOL reports failure. The synchronous API fills this fixed-size buffer.
	ok, _, _ := processMemoryInfo.Call(
		uintptr(windows.CurrentProcess()),
		uintptr(unsafe.Pointer(&counters)),
		uintptr(counters.size),
	)
	if ok == 0 {
		return nil
	}
	size := uint64(counters.workingSet)
	return &size
}
