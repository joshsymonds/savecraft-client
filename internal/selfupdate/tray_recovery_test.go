package selfupdate

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
)

func TestComponentTrayFailedRestore(t *testing.T) {
	path := installFixture(t, "lost-ack")
	prior := installedImageInfo(t, path)
	running := path
	h := trayHandoff{
		stop: func(string, int) (string, error) {
			stopped := running
			running = ""
			return stopped, nil
		},
		restore: func(string, string) error { return os.ErrPermission },
		relaunch: func(_ context.Context, image string) error {
			if !os.SameFile(prior, installedImageInfo(t, image)) {
				t.Fatal("relaunch selected the unconfirmed tray")
			}
			running = image
			return nil
		},
	}
	err := h.restart(t.Context(), path)
	if !errors.Is(err, io.EOF) || !errors.Is(err, os.ErrPermission) || errors.Is(err, errRolledBack) {
		t.Fatalf("expected lost acknowledgment and failed restore: %v", err)
	}
	if running != path+rollbackSuffix || os.SameFile(prior, installedImageInfo(t, path)) {
		t.Fatal("failed restore did not recover from the backup")
	}

	// On retry the same release fails again, but the sharing conflict is gone.
	if _, err = stageCopy(path, path); err != nil {
		t.Fatal(err)
	}
	h.restore = restoreTray
	err = h.restart(t.Context(), path)
	if !errors.Is(err, errRolledBack) || running != path {
		t.Fatalf("retry failed to restore the working tray: %q %v", running, err)
	}
	assertPrevious(t, path)
}
