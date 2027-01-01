package daemon

import (
	"io/fs"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func TestRejectedSameTickEdit(t *testing.T) {
	f := newSyncFixture("d2r")
	f.d.fs = coarseFS{f.fs}
	f.runner.errors = map[string]error{f.game: ErrPluginResultTooLarge}
	f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
	f.d.reconcile(t.Context())
	if len(f.runner.calls) != 1 || f.d.Status().Delivery.Failed != 1 {
		t.Fatal("unchanged rejected bytes should stay parked")
	}
	f.runner.errors = nil
	f.edit("B")
	for range 2 {
		f.d.reconcile(t.Context())
	}
	if len(f.runner.calls) != 2 || string(f.runner.calls[1].SaveBytes) != "B" {
		t.Fatal("missed same-tick correction")
	}
	f.persist(t, 0, true)
	f.checkSettled(t, "B")
}

type revisionFS struct {
	*stampedFS
	rounded, replaced string
}

type replacedFile struct{ fs.FileInfo }

func (replacedFile) Sys() any {
	return &syscall.Stat_t{Dev: 1, Ino: 2, Ctim: syscall.NsecToTimespec(1700000000123456789)}
}

func (files *revisionFS) Stat(path string) (fs.FileInfo, error) {
	info, err := files.stampedFS.Stat(path)
	if err != nil {
		return nil, err
	}
	switch path {
	case files.rounded:
		return slotInfo{info, time.Unix(1700000000, 0)}, nil
	case files.replaced:
		return replacedFile{info}, nil
	}
	return info, nil
}

func TestDirectoryRoundedMtime(t *testing.T) {
	f := newSyncFixture("palworld")
	files := &revisionFS{stampedFS: &stampedFS{fakeFS: f.fs}, rounded: filepath.Join(f.path, "Players", "player1.sav")}
	f.d.fs = files
	f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
	f.persist(t, 0, true)
	f.fs.readFileCount = 0
	for range 2 {
		f.d.reconcile(t.Context())
	}
	if f.fs.readFileCount != 0 {
		t.Fatalf("idle world caused %d reads", f.fs.readFileCount)
	}
	files.changed = files.rounded
	f.fs.files[files.rounded] = []byte("player edit")
	f.d.reconcile(t.Context())
	f.persist(t, 1, true)
}

func TestDirectoryReplacementRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("palworld")
		files := &revisionFS{stampedFS: &stampedFS{fakeFS: f.fs}}
		f.d.fs = files
		f.fs.readErrs = map[string]error{f.member: fs.ErrPermission}
		f.d.scanGame(t.Context(), f.game, f.d.cfg.Games[f.game], false)
		for range maxRetries {
			f.tick(t, time.Minute)
		}
		before := f.fs.readFileCount
		f.tick(t, time.Minute)
		f.d.reconcile(t.Context())
		if before != 3*(maxRetries+1) || f.fs.readFileCount != before || f.d.Status().Delivery.Failed != 1 {
			t.Fatal("unchanged lock did not exhaust bounded retries")
		}
		f.edit("B")
		files.replaced = f.member
		f.d.reconcile(t.Context())
		if f.fs.readFileCount != before+3 {
			t.Fatal("replacement did not receive short read retries")
		}
		f.fs.readErrs = nil
		f.tick(t, time.Second)
		f.persist(t, 0, true)
		_, entries := readTarEntries(t, f.runner.calls[0].SaveBytes)
		if entries["Level.sav"] != "B" {
			t.Fatal("retry did not read the replacement")
		}
		f.checkSettled(t, "B")
	})
}
