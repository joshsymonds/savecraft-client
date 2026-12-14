//go:build !windows

package svcmgr

// WithDaemonInstance leaves instance management to systemd or launchd.
func WithDaemonInstance(_ string, run func() error) error {
	return run()
}
