package daemon

import (
	"testing"
)

func TestQuietLibraryStableMetadata(t *testing.T) {
	files := &stampedFS{fakeFS: &fakeFS{}}
	measureQuietLibrary(t, files, files.fakeFS, func(path string) { files.changed = path })
}

func TestDirectoryReadElisionRequiresSameMembers(t *testing.T) {
	f := newSyncFixture("palworld")
	files := &stampedFS{fakeFS: f.fs}
	f.d.fs = files
	f.event(t)
	f.persist(t, 0, true)
	f.fs.readFileCount = 0
	f.d.announceOnline(t.Context())
	if f.fs.readFileCount != 0 {
		t.Fatal("unchanged unit reread")
	}
	f.fs.dirs[f.path+"/Players"] = nil
	f.d.announceOnline(t.Context())
	if f.fs.readFileCount != 2 || len(f.runner.calls) != 2 {
		t.Fatal("member deletion missed")
	}
	f.persist(t, 1, true)
	f.edit("B")
	files.changed = f.member
	f.d.announceOnline(t.Context())
	f.persist(t, 2, true)
	f.checkSettled(t, "B")
}
