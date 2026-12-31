package svcmgr

import (
	"errors"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/version"
)

type processCheck int

const (
	scopedDispatch processCheck = iota
	verifyStopped
)

// The snapshot and full image query can straddle update publication.
// Either name may survive the rename for the lifetime of the process.
func windowsComponent(name string) bool {
	switch strings.ToLower(name) {
	case "savecraftd.exe", "savecraft-tray.exe", "savecraftd.exe.next.exe", "savecraft-tray.exe.next.exe":
		return true
	}
	return false
}

func checkImage(install, actual string, own bool, mode processCheck) error {
	if actual == "" {
		return errors.New("cannot verify process path")
	}
	installed := strings.EqualFold(filepath.Dir(actual), install) && windowsComponent(filepath.Base(actual))
	if installed && !own {
		return errors.New("installed image is running under a different account")
	}
	if mode == verifyStopped && installed {
		return errors.New("installed Savecraft daemon or tray is still running")
	}
	return nil
}

// Read linker settings without launching either component.
func buildSetting(info *debug.BuildInfo, key string) string {
	for _, setting := range info.Settings {
		if setting.Key == key {
			return setting.Value
		}
	}
	return ""
}

func linkedValue(info *debug.BuildInfo, key string) string {
	var value string
	for arg := range strings.FieldsSeq(buildSetting(info, "-ldflags")) {
		if v, ok := strings.CutPrefix(arg, "main."+key+"="); ok {
			value = v
		}
	}
	return value
}

// Production and staging share the same component GUIDs.
func setupImage(info *debug.BuildInfo, app, command string) bool {
	if info.Path != "github.com/joshsymonds/savecraft-client/cmd/"+command ||
		buildSetting(info, "GOOS") != "windows" || buildSetting(info, "GOARCH") != "amd64" {
		return false
	}
	if name := linkedValue(info, "appName"); name != "" {
		return name == app
	}
	// Before appName the tray used a flavor-specific port.
	port := linkedValue(info, "defaultStatusPort")
	return command == "savecraft-tray" && ((app == "savecraft" && port == "9182") ||
		(app == "savecraft-staging" && port == "9183"))
}

// Match compute-version's mapping from release labels to MSI versions.
// Early trays carried no release label. Their first versioned successor
// supplies the initial floor.
func imageVersion(info *debug.BuildInfo, command string) (string, error) {
	label := linkedValue(info, "version")
	if command == "savecraft-tray" {
		label = linkedValue(info, "releaseVersion")
		if label == "" {
			return "0.0.0", nil
		}
	}
	if dev, ok := strings.CutPrefix(label, "0.0.0-dev."); ok {
		run, _, _ := strings.Cut(dev, ".")
		label = "0.0." + run
	}
	const separators = 2
	if strings.Count(label, ".") == separators {
		for part := range strings.SplitSeq(label, ".") {
			if _, err := strconv.ParseUint(part, 10, 32); err != nil {
				return "", errors.New("invalid component version")
			}
		}
		return label, nil
	}
	return "", errors.New("unknown component version")
}

// ImageFloors identifies newer self-updates, including builds without VERSIONINFO.
// Missing-only mode covers both images. A second repair may refresh only
// the other feature. Never allow a forced MSI repair to undo the floor.
type ImageFloors struct{ Daemon, Tray bool }

// Refresh returns the MSI feature eligible for a separate repair, if any.
func (f *ImageFloors) Refresh() string {
	switch {
	case f.Daemon && !f.Tray:
		return "RefreshTray"
	case f.Tray && !f.Daemon:
		return "RefreshDaemon"
	}
	return ""
}

func (f *ImageFloors) allows(reinstall, mode string) bool {
	if !f.Daemon && !f.Tray {
		return true
	}
	mode = strings.ToLower(mode)
	if mode == "omus" || mode == "vomus" {
		return reinstall != "" && reinstall == f.Refresh()
	}
	// REINSTALLMODE flags are independent. Accept exactly pmus with
	// optional recache (v), in any order, without any overwrite flag.
	flags := []byte(mode)
	slices.Sort(flags)
	return string(flags) == "mpsu" || string(flags) == "mpsuv"
}

func (f *ImageFloors) check(info *debug.BuildInfo, command, incoming string) error {
	v, err := imageVersion(info, command)
	if err != nil {
		return err
	}
	if incoming != "" && version.IsNewer(v, incoming) {
		if command == "savecraftd" {
			f.Daemon = true
		} else {
			f.Tray = true
		}
	}
	return nil
}
