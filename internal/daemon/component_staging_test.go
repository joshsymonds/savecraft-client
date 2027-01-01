package daemon

import (
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestComponentStagingReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		u := &fakeUpdater{checkResult: &CheckResult{Daemon: &UpdateInfo{Version: "2"}}, applyErr: ErrUpdateStorage}
		d := New(Config{Version: "1"}, nil, nil, nil, newFakeWSClient(), nil, u, testLogger())
		d.SetUpdateShutdown(func() { t.Error("shutdown after failed staging") })
		for range 3 {
			d.startCheck(t.Context(), &pb.SourceUpdateAvailable{Version: "2"})
			d.waitForUpdates()
			time.Sleep(time.Second)
		}
		if len(u.applyCalls) != 1 || d.PendingVersion() != "2" || d.Status().UpdateFailure == "" {
			t.Fatalf("staging attempts %d, status %+v", len(u.applyCalls), d.Status())
		}
		if handled, err := d.ApplyPendingUpdate(t.Context()); !handled || err == nil || len(u.applyCalls) != 2 {
			t.Fatalf("manual retry: handled %t, err %v, attempts %d", handled, err, len(u.applyCalls))
		}
	})
}
