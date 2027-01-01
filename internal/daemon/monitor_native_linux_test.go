package daemon_test

import (
	"strings"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/watcher"
)

func newNativeWatcher(t *testing.T) *watcher.FSWatcher {
	t.Helper()
	w, err := watcher.New(watcher.WithDebounceDuration(30 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
	return w
}

func TestSharedNativeWatches(t *testing.T) {
	for _, order := range [][]string{{"file", "a"}, {"a", "file"}, {"a", "b"}, {"b", "a"}} {
		t.Run(strings.Join(order, "-"), func(t *testing.T) {
			daemon.CheckNativeWatch(t, newNativeWatcher(t), order)
		})
	}
}

func TestNativeSubtreeRemoval(t *testing.T) {
	daemon.CheckSubtreeRemoval(t, newNativeWatcher(t))
}
