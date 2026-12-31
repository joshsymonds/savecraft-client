package desktop_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

// Use both writer generations in the same directory. Only the default
// store is eligible, even when the active custom cache is also signed.
func (f *fixture) mixedCache(t *testing.T) func() {
	t.Helper()
	root := filepath.Join(f.home, ".local", "share", "savecraft", "plugins")
	custom := filepath.Join(f.home, "shared", "plugins")
	wasm := read(t, filepath.Join(f.artifacts, "plugins", "echo.wasm"))
	sig := signing.Sign(f.key, wasm)
	var removed, retained []string
	for _, game := range []string{"both", "legacy", "current"} {
		dir := filepath.Join(root, game)
		oldSig, newSig := sig, sig
		if game == "legacy" {
			newSig = []byte("invalid")
		}
		if game == "current" {
			oldSig = []byte("invalid")
		}
		check(t, pluginmgr.NewCache(root).Write(game, "2.0.0", wasm, newSig))
		for name, data := range map[string][]byte{
			"parser.wasm": wasm, "parser.wasm.sig": oldSig, "version.txt": []byte("1.0.0\n"),
			"sha256.txt": fmt.Appendf(nil, "%x\n", sha256.Sum256(wasm)),
		} {
			path := filepath.Join(dir, name)
			write(t, path, data)
			if game == "current" {
				retained = append(retained, path)
			} else {
				removed = append(removed, path)
			}
		}
		current := filepath.Join(dir, "parser.cache")
		if game == "legacy" {
			retained = append(retained, current)
		} else {
			removed = append(removed, current)
		}
		save := filepath.Join(dir, "keep.sav")
		write(t, save, []byte("keep"))
		retained = append(retained, save)
	}
	check(t, pluginmgr.NewCache(custom).Write("custom", "1.0", wasm, sig))
	customFile := filepath.Join(custom, "custom", "parser.cache")
	redirect := filepath.Join(root, "redirect", "parser.cache")
	check(t, os.MkdirAll(filepath.Dir(redirect), 0700))
	check(t, os.Symlink(customFile, redirect))
	oversized := filepath.Join(root, "oversized", "parser.cache")
	write(t, oversized, []byte("{}\n"))
	const sparseSize = 65 << 20
	check(t, os.Truncate(oversized, sparseSize))
	before := map[string][32]byte{}
	for _, path := range append(retained, customFile) {
		before[path] = sha256.Sum256(read(t, path))
	}
	for _, path := range removed {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	return func() {
		for _, path := range removed {
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Errorf("verified cache file remains: %s", path)
			}
		}
		if target, err := os.Readlink(redirect); err != nil || target != customFile {
			t.Error("cache redirect was changed")
		}
		for path, want := range before {
			if sha256.Sum256(read(t, path)) != want {
				t.Errorf("changed %s", path)
			}
		}
		if info, err := os.Stat(oversized); err != nil || info.Size() != sparseSize {
			t.Error("oversized candidate changed")
		}
	}
}
