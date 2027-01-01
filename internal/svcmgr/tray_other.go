//go:build !windows

package svcmgr

// WaitTrayPoll is only required for the Windows installation.
func WaitTrayPoll(_, _, _, _, _ string) bool { return true }
