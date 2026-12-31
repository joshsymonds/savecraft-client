package selfupdate

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

// A normal daemon restart must reclaim a stale link even while the live
// image is mapped and before any network check or further publication.
func TestComponentRestartCleanup(t *testing.T) {
	if name := os.Getenv("SAVECRAFT_TEST_CLEANUP_INSTANCE"); name != "" {
		entered := false
		err := WithInstance(name, false, func() error {
			entered = true
			return nil
		})
		if err != nil || !entered {
			t.Fatalf("start instance: %v", err)
		}
		return
	}
	target := installFixture(t, "")
	if err := publish(target+stageSuffix, target); err != nil {
		t.Fatal(err)
	}
	original := installedImageInfo(t, target)
	seedPrevious(t, target+stageSuffix)
	if err := os.Link(target, target+rollbackSuffix); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), target, "-test.run=^TestComponentRestartCleanup$")
	cmd.Env = append(cmd.Environ(), fmt.Sprintf("SAVECRAFT_TEST_CLEANUP_INSTANCE=cleanup-%d", os.Getpid()))
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("restart: %s %v", out, runErr)
	}
	if !os.SameFile(original, installedImageInfo(t, target)) {
		t.Fatal("changed live daemon during cleanup")
	}
	assertHandoffClean(t, target)
}

func TestComponentInstanceTransfer(t *testing.T) {
	name := fmt.Sprintf("handoff-test-%d", os.Getpid())
	acquired := make(chan struct{})
	finish := make(chan struct{})
	done := make(chan error, 1)
	if err := svcmgr.WithDaemonInstance(name, func() error {
		go func() {
			done <- WithInstance(name, true, func() error {
				close(acquired)
				<-finish
				return nil
			})
		}()
		select {
		case <-acquired:
			return nil
		case err := <-done:
			t.Fatalf("standby did not take ownership: %v", err)
			return err
		}
	}); err != nil {
		t.Fatal(err)
	}
	if running, err := svcmgr.DaemonRunning(name); !running || err != nil {
		t.Errorf("mutex lost: %v", err)
	}
	if err := WithInstance(name, false, func() error { t.Error("competing daemon entered"); return nil }); err != nil {
		t.Error(err)
	}
	close(finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if running, err := svcmgr.DaemonRunning(name); running || err != nil {
		t.Errorf("mutex leaked: %v", err)
	}
}

func TestReapPredecessorRequiresCapturedIdentity(t *testing.T) {
	target := filepath.Join(t.TempDir(), "daemon.exe")
	seedPrevious(t, target)
	original := installedImageInfo(t, target)
	backup := target + rollbackSuffix
	seedPrevious(t, backup)
	if err := reapPredecessor(backup, original); err == nil {
		t.Fatal("removed a different file at the rollback path")
	}
	assertPrevious(t, backup)
}
