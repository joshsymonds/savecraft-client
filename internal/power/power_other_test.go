//go:build !windows

package power

import "testing"

func TestMonitorWithoutNativePowerEvents(t *testing.T) {
	resumed, stop := Monitor(t.Context())
	defer stop()
	if resumed != nil {
		t.Error("expected a nil resume channel when the service manager handles wake")
	}
}
