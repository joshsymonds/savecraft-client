package daemon

import (
	"crypto/ed25519"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func TestColdActivationPreservesOutstandingRevision(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		mgr, cache, registry, _ := signedUpdates(t, f.game)
		if f.game == "palworld" {
			info := registry.manifest[f.game]
			info.Unit, info.Members = unitDirectory, palworldMembers()
			registry.manifest[f.game] = info
		}
		cfg := Config{ConfigDir: t.TempDir(), SourceUUID: "device-one"}
		if err := saveConfigCache(cfg.ConfigDir, cfg.SourceUUID, f.d.cfg.Games); err != nil {
			t.Fatal(err)
		}
		start := func(manager *pluginmgr.Manager) {
			f.d = New(cfg, f.fs, newFakeWatcher(), f.runner, f.ws, manager, nil, testLogger())
			f.d.now = func() time.Time { return f.now }
			f.d.allowedSaveRoots = testAllSaveRoots()
			f.d.loadCachedConfig(t.Context())
			f.d.announceOnline(t.Context())
			f.d.handleSourceLinked(t.Context(), "same")
			f.configureSaves(t)
		}
		start(mgr)
		initial := f.persist(t, 0, false)

		other := newSyncFixture(f.game)
		other.d.cfg.SourceUUID = "device-two"
		other.d.handleSourceLinked(t.Context(), "same")
		other.stored = f.stored
		other.now = f.now.Add(time.Second)
		other.edit("B")
		other.event(t)
		newer := other.persist(t, 0, true)

		// Only the on-disk caches survive. A fresh manager must publish the
		// verified cached parser before the daemon can replay A.
		pub, ok := registry.key.Public().(ed25519.PublicKey)
		if !ok {
			t.Fatal("invalid fixture key")
		}
		registry.download = func(url string) { t.Fatalf("unexpected download on restart: %s", url) }
		f.now = f.now.Add(2 * time.Second)
		start(pluginmgr.NewManager(registry, cache, registry, pub, testLogger()))
		if registry.loads != 2 || countEventType(f.ws, "pluginUpdated") != 2 {
			t.Fatalf("expected two publications, loads=%d events=%v", registry.loads, f.ws.sentEventTypes())
		}
		rejectReplay := func(i int, previous *pb.PushSave) *pb.PushSave {
			t.Helper()
			replay := f.push(t, i)
			if !proto.Equal(replay.ParsedAt, initial.ParsedAt) ||
				!replay.ParsedAt.AsTime().Before(newer.ParsedAt.AsTime()) {
				t.Fatalf("A at %v replayed at %v over B at %v", initial.ParsedAt, replay.ParsedAt, newer.ParsedAt)
			}
			if replay.GetPushId() == previous.GetPushId() {
				t.Fatalf("replay %d reused the previous attempt ID", i)
			}
			checkSnapshotSections(t, replay, f.runner.results[f.game].Sections)
			f.reject(t, replay, pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
			return replay
		}
		replay := rejectReplay(1, initial)
		f.tick(t, time.Second)
		rejectReplay(2, replay)

		f.edit("C")
		f.event(t)
		f.tick(t, time.Second)
		if edit := f.persist(t, 3, true); !edit.ParsedAt.AsTime().After(newer.ParsedAt.AsTime()) {
			t.Fatal("changed input inherited the replay timestamp")
		}
		f.checkSettled(t, "C")
	})
}
