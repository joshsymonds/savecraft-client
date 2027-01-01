package svcmgr

import (
	"path/filepath"
	"testing"
)

func TestRepairMissingTrayProfileFloor(t *testing.T) {
	dir := t.TempDir()
	install := windowsInstall{
		daemon: filepath.Join(dir, "savecraftd.exe"),
		tray:   filepath.Join(dir, "savecraft-tray.exe"),
	}
	buildSetupImages(t, setupImageModule(t), dir, "savecraft", "./savecraftd")
	cache := savedTrayCache(t)

	// Match the synthetic daemon's version so only the missing tray's
	// journal can prevent repair from reaching the apply callback.
	check := func(allowed bool) {
		t.Helper()
		applied := false
		_, err := install.checkImages("savecraft", "registered", "repair", "1.0.0", func() error {
			applied = true
			return nil
		})
		if (err == nil) != allowed || applied != allowed {
			t.Fatalf("allowed=%t, applied=%t, err=%v", allowed, applied, err)
		}
	}
	check(true)
	writeTrayFloor(t, cache, install.tray)
	check(false)
}
