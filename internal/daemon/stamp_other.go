//go:build !linux && !windows

package daemon

import "io/fs"

// Size and modification time alone cannot establish content identity.
// Check them across the read, leaving inode zero to disable read elision.
func observationStamp(_ string, info fs.FileInfo) (fileStamp, bool) {
	return fileStamp{size: info.Size(), modified: info.ModTime()}, info.Mode().IsRegular()
}
