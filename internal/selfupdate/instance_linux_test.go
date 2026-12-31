package selfupdate

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// Removal takes an exclusive lock on the profile directory. Both the
// original and a replacement daemon must retain a shared lock throughout.
func TestHandoffExcludesProfileRemoval(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	profile, err := unix.Open(home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(profile)
	for _, replacement := range []bool{false, true} {
		entered := false
		err = WithInstance("savecraft", replacement, func() error {
			entered = true
			if lockErr := unix.Flock(profile, unix.LOCK_EX|unix.LOCK_NB); lockErr == nil {
				t.Errorf("removal acquired active profile, replacement=%v", replacement)
			} else if !errors.Is(lockErr, unix.EWOULDBLOCK) {
				t.Fatal(lockErr)
			}
			return nil
		})
		if err != nil || !entered {
			t.Fatalf("start: %v", err)
		}
		if err = unix.Flock(profile, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		err = WithInstance("savecraft", replacement, func() error { t.Error("started during removal"); return nil })
		if err == nil {
			t.Error("removal conflict not reported")
		}
		staging := false
		err = WithInstance("savecraft-staging", replacement, func() error {
			staging = true
			return nil
		})
		if err != nil || !staging {
			t.Fatalf("production removal blocked staging, replacement=%v: %v", replacement, err)
		}
		if err = unix.Flock(profile, unix.LOCK_UN); err != nil {
			t.Fatal(err)
		}
	}
}
