package daemon

import (
	"testing"
	"unsafe"
)

func TestHealthWorkingSet(t *testing.T) {
	var counters processMemoryCounters
	word := unsafe.Sizeof(uintptr(0))
	if unsafe.Sizeof(counters) != 8+8*word || unsafe.Offsetof(counters.workingSet) != 8+word {
		t.Fatal("PROCESS_MEMORY_COUNTERS layout")
	}
	if size := residentBytes(); size == nil || *size == 0 || *size%4096 != 0 {
		t.Fatal("missing working set in bytes")
	}
}
