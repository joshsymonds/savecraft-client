package svcmgr

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMissingComponentDestination(t *testing.T) {
	target := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	for _, state := range []uintptr{^uintptr(0), 0, 1, 2, 3, 4, 5} {
		want := state == 0 || state == 2 || state == 3
		if validComponentPath(state, target, target) != want || validComponentPath(state, "", target) ||
			validComponentPath(state, target+".other", target) {
			t.Fatalf("unexpected component path decision for state %d", state)
		}
	}
	if err := os.WriteFile(target, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	if validComponentPath(0, target, target) || validComponentPath(2, target, target) {
		t.Fatal("missing-component status accepted for a present file")
	}
}
