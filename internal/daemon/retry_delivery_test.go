package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

type replacingSlot struct {
	*transientStat
	replace string
}

func (s *replacingSlot) ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error {
	err := s.fakeFS.ReadSave(ctx, path, dst, allowed)
	if err == nil && path == s.replace {
		s.files[path], s.times[path] = []byte("new"), time.Unix(30, 0)
		s.replace = ""
	}
	return err
}

func TestSlotReplacedAfterOpeningStatFailure(t *testing.T) {
	f := newSyncFixture("d2r")
	a := filepath.Join(filepath.Dir(f.path), "A.d2s")
	times := map[string]time.Time{a: time.Unix(10, 0), f.path: time.Unix(20, 0)}
	files := &replacingSlot{transientStat: &transientStat{timedSlots: timedSlots{f.fs, times}}}
	files.files[a], files.files[f.path] = []byte("old"), []byte("mid")
	f.d.fs, f.d.runner = files, &slotRunner{shared: true}
	f.event(t)
	if p := f.persist(t, 0, true); p.Summary != "mid" {
		t.Fatal("missing newer confirmed slot")
	}
	files.fail, files.replace = a, a
	f.d.parseAndPush(t.Context(), f.game, a, filepath.Base(a), nil, true)
	if countEventType(f.ws, "pushSave") != 1 || files.replace != "" {
		t.Fatal("expected an interrupted read without a rollback")
	}
	f.tick(t, time.Second)
	if p := f.persist(t, 1, true); p.Summary != "new" || f.d.lastPushedSectionHashes[gamePath{f.game, a}] == nil {
		t.Fatal("retry did not confirm the replacement")
	}
}

// CheckInvalidFinalResult drives a signed runner through the same delivery
// path as an enrolled game, including the receipt for the initial inventory.
func CheckInvalidFinalResult(t *testing.T, runner Runner) {
	t.Helper()
	root := filepath.FromSlash("/saves/g")
	path := filepath.Join(root, "S.sav")
	cfg := GameConfig{SavePath: root, Enabled: true, FileExtensions: []string{".sav"}}
	const prefix = `{"type":"result","identity":{"gameId":"g","saveName":"S"},"sections":`
	files := &fakeFS{
		dirs:  map[string][]string{root: {"S.sav"}},
		files: map[string][]byte{path: []byte(prefix + `{"inventory":{"data":{"count":1}}}}` + "\n")},
	}
	ws := newFakeWSClient()
	ws.isConnected = true
	config := Config{Games: map[string]GameConfig{"g": cfg}}
	d := New(config, files, newFakeWatcher(), runner, ws, nil, nil, testLogger())
	d.scanGame(t.Context(), "g", cfg, false)
	p := confirmDelivery(t, d, ws, 0)
	if p.Identity.Name != "S" || len(p.Sections) != 1 || p.Sections[0].Name != "inventory" ||
		d.lastPushedSectionHashes[gamePath{"g", path}] == nil {
		t.Fatal("initial inventory was not confirmed")
	}
	files.files[path] = []byte(prefix + "{}}\n" + prefix + "[]}\n")
	d.handleFileEvent(t.Context(), FileEvent{Path: path, Op: FileModify})
	if countEventType(ws, "pushSave") != 1 || countEventType(ws, "parseFailed") != 1 {
		t.Fatal("invalid final result cleared the confirmed inventory")
	}
}
