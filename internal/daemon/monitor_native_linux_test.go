package daemon_test

import (
	"strings"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/watcher"
)

func TestSharedNativeWatches(t *testing.T) {
	for _, order := range [][]string{{"file", "a"}, {"a", "file"}, {"a", "b"}, {"b", "a"}} {
		t.Run(strings.Join(order, "-"), func(t *testing.T) {
			w, err := watcher.New(watcher.WithDebounceDuration(30 * time.Millisecond))
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			daemon.CheckNativeWatch(t, w, order)
		})
	}
}

func TestNativeSubtreeRemoval(t *testing.T) {
	w, err := watcher.New(watcher.WithDebounceDuration(30 * time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	daemon.CheckSubtreeRemoval(t, w)
}
