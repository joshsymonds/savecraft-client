//go:build !linux && !windows

package daemon

func residentBytes() *uint64 { return nil }
