package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	installer "github.com/joshsymonds/savecraft-client/install/windows"
)

const testApp = "savecraft"

func makeUpdate(t *testing.T, source string) string {
	t.Helper()
	dir := filepath.Join(filepath.Dir(source), "update")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "Old Name.MSI")
	if err := os.WriteFile(path, []byte("update"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireEmpty(t *testing.T, base string) {
	t.Helper()
	if entries, err := os.ReadDir(base); err != nil || len(entries) != 0 {
		t.Fatalf("staging leftovers %v, err %v", entries, err)
	}
}

func TestInspectionTimeout(t *testing.T) {
	base := t.TempDir()
	err := withStaging(base, testApp, []byte("release"), func(source string) error {
		makeUpdate(t, source)
		return context.DeadlineExceeded
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("inspection error = %v", err)
	}
	requireEmpty(t, base)
}

func requirePinned(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("overwrite"), 0600); err == nil {
		t.Fatalf("wrote pinned %s", path)
	}
	if err := os.Remove(path); err == nil {
		t.Fatalf("deleted pinned %s", path)
	}
	if _, err := os.ReadFile(path); err != nil {
		t.Fatal(err)
	}
}

func registration(path string) installer.Registration {
	return installer.Registration{
		Filename: filepath.Base(path),
		Digest:   fmt.Sprintf("%x", sha256.Sum256([]byte("update"))),
	}
}

func TestConversionLifetime(t *testing.T) {
	base := t.TempDir()
	err := withStaging(base, testApp, []byte("release"), func(source string) error {
		update := makeUpdate(t, source)
		bad := registration(update)
		bad.Digest = fmt.Sprintf("%x", sha256.Sum256([]byte("changed")))
		if err := withUpdate(source, bad, func(string) error {
			t.Fatal("accepted changed package")
			return nil
		}); err == nil {
			t.Fatal("missing digest error")
		}
		update = makeUpdate(t, source)
		if err := withUpdate(source, registration(update), func(path string) error {
			requirePinned(t, source)
			requirePinned(t, path)
			return nil
		}); err != nil {
			return err
		}
		if _, err := os.Stat(filepath.Dir(update)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("update survived conversion: %v", err)
		}
		requirePinned(t, source)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	requireEmpty(t, base)
}

func TestInterruptedStaging(t *testing.T) {
	if base := os.Getenv("TEST_INTERRUPTED_SETUP"); base != "" {
		err := withStaging(base, testApp, []byte("release"), func(source string) error {
			return withUpdate(source, registration(makeUpdate(t, source)), func(update string) error {
				requirePinned(t, source)
				requirePinned(t, update)
				os.Exit(77) // Both pins are live. No deferred cleanup runs.
				return nil
			})
		})
		t.Fatalf("staging = %v", err)
	}

	base := t.TempDir()
	var previous string
	for range 2 {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInterruptedStaging$")
		cmd.Env = append(os.Environ(), "TEST_INTERRUPTED_SETUP="+base)
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 77 {
			t.Fatalf("interruption: %v %s", err, out)
		}
		attempts, err := filepath.Glob(filepath.Join(base, "SavecraftSetup-*", "msi-*"))
		if err != nil || len(attempts) != 1 || attempts[0] == previous {
			t.Fatalf("expected one fresh attempt, got %v, err %v", attempts, err)
		}
		previous = attempts[0]
	}
	if err := withStaging(base, testApp, []byte("retry"), func(source string) error {
		if _, err := os.Stat(previous); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("previous attempt survived retry: %v", err)
		}
		requirePinned(t, source)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	requireEmpty(t, base)
}

func TestBusyUpdateBlocksRestaging(t *testing.T) {
	base := t.TempDir()
	var pin *os.File
	err := withStaging(base, testApp, []byte("release"), func(source string) error {
		var err error
		pin, err = pinPackage(makeUpdate(t, source), sha256.Sum256([]byte("update")))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := withStaging(base, testApp, nil, func(string) error {
		t.Fatal("restaged while the old update was in use")
		return nil
	}); err == nil {
		t.Fatal("expected sharing violation")
	}
	requirePinned(t, pin.Name())
	pin.Close()
	if err := withStaging(base, testApp, []byte("retry"), func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	requireEmpty(t, base)
}

func TestCleanupBoundaries(t *testing.T) {
	for _, tc := range []string{"unmarked", "hard link", "multiple files", "directory", "directory link"} {
		t.Run(tc, func(t *testing.T) {
			base := t.TempDir()
			var keep string
			err := withStaging(base, testApp, []byte("release"), func(source string) error {
				dir := filepath.Dir(source)
				update := filepath.Join(dir, "update")
				switch tc {
				case "directory link":
					outside := t.TempDir()
					keep = filepath.Join(outside, "unrelated.msi")
					if err := os.WriteFile(keep, []byte("update"), 0600); err != nil {
						return err
					}
					if err := os.Symlink(outside, update); err != nil {
						t.Skipf("directory links unavailable: %v", err)
					}
					return nil
				case "directory":
					keep = filepath.Join(update, "other.msi", "unrelated")
					if err := os.MkdirAll(filepath.Dir(keep), 0700); err != nil {
						return err
					}
					return os.WriteFile(keep, []byte("update"), 0600)
				case "unmarked":
					keep = makeUpdate(t, source)
					return os.Remove(filepath.Join(dir, ownerFile))
				case "hard link":
					keep = makeUpdate(t, source)
					return os.Link(keep, filepath.Join(base, "unrelated"))
				default:
					keep = makeUpdate(t, source)
					return os.WriteFile(filepath.Join(update, "other.msi"), nil, 0600)
				}
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := withStaging(base, testApp, nil, func(string) error { return nil }); err == nil {
				t.Fatal("expected unsafe staging to block retry")
			}
			if data, err := os.ReadFile(keep); err != nil || string(data) != "update" {
				t.Fatalf("changed unrelated file: %q, %v", data, err)
			}
		})
	}
}
