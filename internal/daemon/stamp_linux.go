package daemon

import (
	"io/fs"
	"syscall"
	"time"
)

// Require both file identity and a high resolution change time. A game can
// preserve size and mtime across an edit or replace the entire file.
func stableStamp(info fs.FileInfo) (fileStamp, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Ino == 0 || st.Ctim.Nsec%1_000_000 == 0 ||
		info.ModTime().Nanosecond()%1_000_000 == 0 {
		return fileStamp{}, false
	}
	return fileStamp{device: st.Dev, inode: st.Ino, size: info.Size(),
		modified: info.ModTime(), changed: time.Unix(st.Ctim.Unix())}, true
}
