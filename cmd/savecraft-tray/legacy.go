package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"path/filepath"
	"runtime/debug"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

// Only inspect handle tables for plausible same-flavor supervisors. A
// renamed copy can block startup but is never a shutdown target.
func legacyTrayConflict(target, image string, holdsMutex func() (bool, error)) (bool, error) {
	if image == "" {
		return false, errors.New("unknown process image")
	}
	if strings.EqualFold(target, image) {
		image = target
	}
	other, err := buildinfo.ReadFile(image)
	if err != nil {
		// Most running images aren't Go programs. An unreadable tray,
		// however, must not be taken as proof that startup is safe.
		if !legacyTrayName(target, filepath.Base(image)) {
			return false, nil
		}
		held, probeErr := holdsMutex()
		if probeErr != nil || !held {
			return false, probeErr
		}
		return false, fmt.Errorf("identify legacy mutex holder: %w", err)
	}
	return legacyBuildConflict(other, holdsMutex)
}

func legacyBuildConflict(other *debug.BuildInfo, holdsMutex func() (bool, error)) (bool, error) {
	self, ok := debug.ReadBuildInfo()
	if !ok || self.Path == "" {
		return false, errors.New("cannot identify current tray")
	}
	if other.Path != self.Path {
		return false, nil
	}
	flavor := svcmgr.TrayFlavor(other)
	if flavor != "" && flavor != appName {
		return false, nil
	}
	held, err := holdsMutex()
	if held && flavor == "" {
		return false, errors.New("unknown legacy tray flavor")
	}
	return held, err
}

func legacyTrayName(target, name string) bool {
	return strings.EqualFold(name, filepath.Base(target)) || strings.EqualFold(name, installedTrayName) ||
		strings.EqualFold(name, stagedTrayName)
}
