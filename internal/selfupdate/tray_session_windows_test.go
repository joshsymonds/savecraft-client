package selfupdate

import (
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
)

func TestComponentTrayStopSession(t *testing.T) {
	path := installFixture(t, "ready")
	// A recovery launch must be found at the backup name on the next retry.
	backup := path + rollbackSuffix
	if err := publish(path+stageSuffix, backup); err != nil {
		t.Fatal(err)
	}
	tray, err := handoff.Start(exec.CommandContext(t.Context(), backup))
	if err != nil {
		t.Fatal(err)
	}
	defer tray.Abort()

	var session uint32
	if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &session); err != nil {
		t.Fatal(err)
	}
	// Simulate the same installation being updated from another login.
	if stopped, err := stopSessionTray(path, 0, session+1); err != nil || stopped != "" {
		t.Fatalf("stopped tray across sessions: %q %v", stopped, err)
	}
	if stopped, err := stopTray(path, tray.PID()); err != nil || stopped != "" {
		t.Fatalf("stopped standby: %q %v", stopped, err)
	}
	if stopped, err := stopTray(path, 0); err != nil || stopped != backup {
		t.Fatalf("failed to stop local tray: %q %v", stopped, err)
	}
}
