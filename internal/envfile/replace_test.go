package envfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInterruptedReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "env")
	if err := os.WriteFile(path, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("interrupted")
	err := replace(path, "replacement", func(from, to string) error {
		if filepath.Dir(from) != dir || to != path {
			t.Error("non-local staging")
		}
		return interrupted
	})
	if !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("staging residue: %v %v", entries, err)
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != "keep" {
		t.Fatal("prior file changed")
	}
}
