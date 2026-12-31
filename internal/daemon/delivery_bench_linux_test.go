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

func BenchmarkDeliveryStableReconnect(b *testing.B) {
	benchmarkWarmReconnect(b, func(files *fakeFS) FS { return &stampedFS{fakeFS: files} })
}
