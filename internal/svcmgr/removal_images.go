package svcmgr

import (
	"errors"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
	"github.com/joshsymonds/savecraft-client/internal/version"
)

const trayCommand = "savecraft-tray"

type processCheck int

const (
	scopedDispatch processCheck = iota
	verifyStopped
)

// The snapshot and full image query can straddle update publication.
// Either name may survive the rename for the lifetime of the process.
func windowsComponent(name string) bool {
	switch strings.ToLower(name) {
	case "savecraftd.exe", "savecraft-tray.exe",
		"savecraftd.exe" + updatefile.StageSuffix, "savecraft-tray.exe" + updatefile.StageSuffix,
		"savecraftd.exe" + updatefile.RollbackSuffix, "savecraft-tray.exe" + updatefile.RollbackSuffix:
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
	if command == trayCommand {
		// Setup must see an explicit flavor or a historical port.
		return (linkedValue(info, "appName") != "" || linkedValue(info, "defaultStatusPort") != "") &&
			TrayFlavor(info) == app
	}
	return linkedValue(info, "appName") == app && app != ""
}

// TrayFlavor resolves both current and historical tray release flags.
func TrayFlavor(info *debug.BuildInfo) string {
	var flavor string
	for _, setting := range info.Settings {
		if setting.Key != "-ldflags" {
			continue
		}
		var ok bool
		flavor, ok = trayFlavorFlags(flavor, setting.Value)
		if !ok {
			return ""
		}
	}
	if flavor == "" {
		// The original tray used port 9182 without release flags.
		return "savecraft"
	}
	return flavor
}

func trayFlavorFlags(flavor, flags string) (string, bool) {
	const production, staging = "savecraft", "savecraft-staging"
	for arg := range strings.FieldsSeq(flags) {
		arg = strings.Trim(strings.TrimPrefix(arg, "-X="), "'\"")
		key, _, ok := strings.Cut(arg, "=")
		if !ok || (key != "main.appName" && key != "main.defaultStatusPort") {
			continue
		}
		var value string
		switch arg {
		case "main.defaultStatusPort=9182", "main.appName=savecraft":
			value = production
		case "main.defaultStatusPort=9183", "main.appName=savecraft-staging":
			value = staging
		default:
			if key == "main.defaultStatusPort" && flavor != "" {
				continue
			}
			return "", false
		}
		if flavor != "" && flavor != value {
			return "", false
		}
		flavor = value
	}
	return flavor, true
}

// Match compute-version's mapping from release labels to MSI versions.
// Early trays carried no release label. Their first versioned successor
// supplies the initial floor.
func imageVersion(info *debug.BuildInfo, command string) (string, error) {
	label := linkedValue(info, "version")
	if command == trayCommand {
		label = linkedValue(info, "releaseVersion")
		if label == "" {
			return "0.0.0", nil
		}
	}
	return msiVersion(label)
}

func msiVersion(label string) (string, error) {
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

// Match daemon startup without loading the profile into the installer process.
func trayCacheDir(app string) (string, error) {
	const key = "SAVECRAFT_CACHE_DIR"
	if dir := os.Getenv(key); dir != "" {
		return dir, nil
	}
	path := envfile.EnvFilePath(app)
	if err := envfile.Secure(path); err != nil {
		return "", errors.New("cannot verify tray cache configuration")
	}
	vars, err := envfile.Read(path)
	if err != nil {
		return "", errors.New("cannot read tray cache configuration")
	}
	if dir := vars[key]; dir != "" {
		return dir, nil
	}
	return pluginmgr.DefaultCacheDir(app), nil
}

// Even missing-only MSI mode installs an absent tray. Refuse older media
// before setup can stop processes or restore a release below the journal.
func checkMissingTray(app, path, incoming string) error {
	cache, err := trayCacheDir(app)
	if err != nil {
		return err
	}
	record, err := updatefile.ReadTrayRecord(filepath.Join(cache, "updates"), path)
	if err != nil {
		return errors.New("cannot verify tray release journal")
	}
	if record.Version == "" {
		return nil
	}
	floor, err := msiVersion(record.Version)
	if err != nil || version.IsNewer(floor, incoming) {
		return errors.New("missing tray requires a newer Savecraft installer")
	}
	return nil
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
	// Removal needs verified ownership but never overwrites a version.
	if incoming == "" {
		return nil
	}
	v, err := imageVersion(info, command)
	if err != nil {
		return err
	}
	if version.IsNewer(v, incoming) {
		if command == "savecraftd" {
			// The original daemon predates profile-bound startup and MSI
			// removal. Never run its setup or replace its unlabeled tray
			// from older media. The current release must supersede it.
			const layout = "github.com/joshsymonds/savecraft-client/internal/svcmgr.msiLayout="
			if !strings.Contains(buildSetting(info, "-ldflags"), layout) {
				return errors.New("newer daemon requires a newer Savecraft installer")
			}
			f.Daemon = true
		} else {
			f.Tray = true
		}
	}
	return nil
}
