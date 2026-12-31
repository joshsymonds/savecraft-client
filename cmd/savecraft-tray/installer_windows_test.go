package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiagnosticsMissingInstalledDaemon(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "CANARY")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// No adjacent daemon. Setup must fail before touching Task Scheduler.
	if err := installWithLog(filepath.Join(dir, "tray.exe")); err == nil {
		t.Fatal("missing daemon did not fail startup")
	}
	log, err := os.ReadFile(filepath.Join(dir, "startup.log"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(log)
	if strings.Contains(got, "CANARY") || !strings.Contains(got, "daemon version") ||
		!strings.Contains(got, "run savecraftd.exe setup") {
		t.Errorf("unsafe or incomplete startup log: %q", got)
	}
}
