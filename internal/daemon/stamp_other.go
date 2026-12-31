//go:build !linux

package daemon

import "io/fs"

// Size and modification time alone cannot establish content identity.
func stableStamp(_ fs.FileInfo) (fileStamp, bool) { return fileStamp{}, false }
