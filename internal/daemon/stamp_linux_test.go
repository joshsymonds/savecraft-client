package daemon

import (
	"io/fs"
	"syscall"
	"testing"
	"time"
)

type stampedFS struct {
	*fakeFS
	changed string
}

type stampedFile struct {
	fs.FileInfo
	changeTime int64
}

func (s stampedFile) ModTime() time.Time { return time.Unix(1700000000, 123456789) }
func (s stampedFile) Sys() any {
	st := &syscall.Stat_t{Dev: 1, Ino: 1}
	st.Ctim = syscall.NsecToTimespec(s.changeTime)
	return st
}

func (s *stampedFS) Stat(path string) (fs.FileInfo, error) {
	info, err := s.fakeFS.Stat(path)
	if err != nil || info.IsDir() {
		return info, err
	}
	stamp := int64(1700000000123456789)
	if path == s.changed {
		stamp += 100
	}
	return stampedFile{FileInfo: info, changeTime: stamp}, nil
}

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
	f.edit("B")
	files.changed = f.member
	f.d.announceOnline(t.Context())
	f.persist(t, 1, true)
	f.checkSettled(t, "B")
}
