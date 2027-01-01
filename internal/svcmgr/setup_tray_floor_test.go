package svcmgr

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
)

func TestMissingTrayReleaseFloor(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("SAVECRAFT_CACHE_DIR", cache)
	tray := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	journal := updatefile.TrayRecordPath(filepath.Join(cache, "updates"), tray)
	if err := os.MkdirAll(filepath.Dir(journal), 0o700); err != nil {
		t.Fatal(err)
	}
	check := func(path, incoming string, allowed bool) {
		t.Helper()
		err := checkMissingTray("savecraft", path, incoming)
		if (err == nil) != allowed {
			t.Errorf("media %s, allowed=%t: %v", incoming, allowed, err)
		}
	}
	write := func(record string) {
		t.Helper()
		if err := os.WriteFile(journal, []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check(tray, "1.2.0", true)
	write(`{"version":"1.3.0","sha256":"fixture"}`)
	check(tray, "1.2.0", false)
	check(tray, "1.3.0", true)
	check(tray, "1.4.0", true)
	check(filepath.Join(t.TempDir(), "savecraft-tray.exe"), "1.2.0", true)

	write(`{"version":"0.0.0-dev.100.a1b2c3d","observed":true}`)
	check(tray, "0.0.99", false)
	check(tray, "0.0.100", true)
	write(`{"version":"1.2.0","observed":true,"pending":{"version":"1.3.0","sha256":"fixture"}}`)
	check(tray, "1.2.0", false)
	if err := os.WriteFile(tray+updatefile.StageSuffix, []byte("unpublished"), 0o600); err != nil {
		t.Fatal(err)
	}
	check(tray, "1.2.0", true)
	write(`{"version":"bad","observed":true}`)
	check(tray, "1.2.0", false)
	write("{")
	check(tray, "1.2.0", false)
}
