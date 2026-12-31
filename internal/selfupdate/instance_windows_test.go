package selfupdate

import (
	"fmt"
	"os"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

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
