package daemon

import (
	"bytes"
	"math"
	"os"
	"strconv"
)

// statm's second field is current resident pages, not virtual or peak size.
func residentBytes() *uint64 {
	file, err := os.Open("/proc/self/statm")
	if err != nil {
		return nil
	}
	defer file.Close()
	var buf [256]byte
	n, err := file.Read(buf[:])
	if err != nil || n == len(buf) {
		return nil
	}
	return residentPages(buf[:n], uint64(os.Getpagesize())) // #nosec G115 -- positive kernel page size
}

func residentPages(data []byte, pageSize uint64) *uint64 {
	fields := bytes.Fields(data)
	if len(fields) < 2 || pageSize == 0 {
		return nil
	}
	pages, err := strconv.ParseUint(string(fields[1]), 10, 64)
	if err != nil || pages > math.MaxUint64/pageSize {
		return nil
	}
	size := pages * pageSize
	return &size
}
