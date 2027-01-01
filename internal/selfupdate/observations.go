package selfupdate

import "errors"

// InstalledTrayVersion reads the release metadata of the installed image.
// A missing or unstamped tray has no observed release.
func (u *HTTPUpdater) InstalledTrayVersion() string {
	return installedVersion(u.trayPath, trayVersionFlag)
}

// RolledBack distinguishes a completed restore from a failed startup.
func RolledBack(err error) bool { return errors.Is(err, errRolledBack) }
