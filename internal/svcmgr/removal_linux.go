package svcmgr

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const unitInactive = "inactive"

func confirmProcessesStopped(cfg Config, system removalSystem) error {
	// A manual installation can gain a unit during remote deregistration.
	if system.noService {
		if err := verifyNoService(cfg, system); err != nil {
			return err
		}
	}
	return checkProcesses(system.proc, cfg)
}

func prepareLinuxRemoval(cfg Config, system removalSystem, plan *removalPlan) (removalFile, error) {
	if system.noService {
		return removalFile{}, verifyNoService(cfg, system)
	}
	unit, err := inspectFile(unitFilePath(cfg))
	if err != nil {
		return removalFile{}, err
	}
	if unit.info != nil {
		return unit, stopLinuxUnit(cfg, system.run, unit)
	}
	// A new login may search different XDG roots. Even a not-found reply
	// cannot authorize changes to a previous login's installation.
	if plan.binary.info != nil || len(plan.files) != 0 || plan.sharedConfig {
		return removalFile{}, ErrUnverifiedService
	}
	return removalFile{}, verifyNoService(cfg, system)
}

func removeService(cfg Config, system removalSystem, plan *removalPlan, finish func() error) error {
	command := filepath.Join(os.Getenv("HOME"), ".local", "bin", cfg.Name)
	var link removalFile
	if plan.binary.path == privateBinary(command) {
		var err error
		link, err = inspectInstalledLink(command, plan.binary.path)
		if err != nil {
			return fmt.Errorf("verify installed command: %w", err)
		}
	}
	unit, prepareErr := prepareLinuxRemoval(cfg, system, plan)
	if prepareErr != nil {
		return prepareErr
	}
	return withProfileLock(cfg.AppName, unix.LOCK_EX, func() error {
		if err := checkProcesses(system.proc, cfg); err != nil {
			return err
		}
		// Keep the stopped unit as evidence for a retry until the profile
		// has been cleaned. Leave the installed command until last.
		if err := finish(); err != nil {
			return err
		}
		if unit.info != nil {
			if err := unit.removeUnit(system.run, plan.binary, link); err != nil {
				return fmt.Errorf("remove service unit: %w", err)
			}
		} else if plan.binary.info != nil {
			return plan.binary.removeCommand(link)
		}
		return nil
	})
}

// Keep the verified unit and any remaining login links recoverable until
// both reload and binary removal succeed. Disable may already have unlinked them.
func (f removalFile) removeUnit(run commandRunner, binary, link removalFile) error {
	links, err := loginLinks(f.path)
	if err != nil {
		return err
	}
	reloaded := false
	err = withdrawFiles(append(links, f), func() error {
		if reloadErr := systemctlRun(run, "daemon-reload"); reloadErr != nil {
			return reloadErr
		}
		reloaded = true
		if binary.info != nil {
			return binary.removeCommand(link)
		}
		return nil
	})
	if err != nil && reloaded {
		// Let the manager rediscover the restored unit for an ordinary retry.
		return errors.Join(err, systemctlRun(run, "daemon-reload"))
	}
	return err
}

func (f removalFile) removeCommand(link removalFile) error {
	if link.info == nil {
		return f.remove()
	}
	return withdrawFiles([]removalFile{link}, f.remove)
}

// Nest the private claims so a failure restores every name in reverse order.
func withdrawFiles(files []removalFile, finish func() error) error {
	if len(files) == 0 {
		return finish()
	}
	file := files[0]
	dir, err := openDirectory(filepath.Dir(file.path))
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	name := filepath.Base(file.path)
	if checkErr := file.checkRemovalTarget(dir, name); checkErr != nil {
		return checkErr
	}
	return file.removeStaged(dir, name, func() error {
		return withdrawFiles(files[1:], finish)
	})
}

// Only linkLoginUnit's direct, absolute links to the verified XDG unit
// qualify. Inspect the link itself under a verified parent, never its target.
func loginLinks(unit string) ([]removalFile, error) {
	login := loginUnit(os.Getenv("HOME"), unit)
	if login == unit {
		return nil, nil
	}
	var links []removalFile
	for _, path := range []string{login, wantsUnit(login)} {
		link, err := inspectInstalledLink(path, unit)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	return links, nil
}

func inspectInstalledLink(path, targetPath string) (removalFile, error) {
	dir, err := openDirectory(filepath.Dir(path))
	if err != nil {
		return removalFile{}, err
	}
	defer closeDirectory(dir)
	name := filepath.Base(path)
	info, err := dir.Lstat(name)
	if err != nil {
		return removalFile{}, fmt.Errorf("inspect installed link: %w", err)
	}
	target, err := dir.Readlink(name)
	if err != nil || target != targetPath {
		return removalFile{}, ErrUnverifiedService
	}
	link := removalFile{path, info}
	if info.Mode()&os.ModeSymlink == 0 || link.checkRemovalTarget(dir, name) != nil {
		return removalFile{}, errTargetChanged
	}
	return link, nil
}

func matchesFragment(unit, fragment string) bool {
	if unit == "" {
		return fragment == ""
	}
	links, err := loginLinks(unit)
	if err != nil {
		return false
	}
	if fragment == unit {
		return true
	}
	for _, link := range links {
		if fragment == link.path && fragment == loginUnit(os.Getenv("HOME"), unit) {
			return true
		}
	}
	return false
}

func verifyNoService(cfg Config, system removalSystem) error {
	unit := unitFilePath(cfg)
	paths := []string{unit, wantsUnit(unit)}
	if login := loginUnit(os.Getenv("HOME"), unit); login != unit {
		paths = append(paths, login, wantsUnit(login))
	}
	for _, path := range paths {
		file, err := inspectFile(path)
		if err != nil || file.info != nil {
			return errors.Join(ErrUnverifiedService, err)
		}
	}
	if _, err := systemdState(system.run, cfg.Name+".service", ""); err != nil {
		if system.noService && errors.Is(err, exec.ErrNotFound) && noSystemdRuntime(system.runDir) {
			return nil
		}
		return errors.Join(ErrUnverifiedService, err)
	}
	return nil
}

// A missing systemctl alone can mean a restricted PATH on a systemd host.
// Require the system and user manager runtime paths to be absent as well.
func noSystemdRuntime(runDir string) bool {
	if runDir == "" {
		return false
	}
	paths := []string{
		filepath.Join(runDir, "systemd/system"),
		filepath.Join(runDir, "user", strconv.Itoa(os.Getuid()), "systemd/private"),
	}
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		paths = append(paths, filepath.Join(runtimeDir, "systemd/private"))
	}
	for _, path := range paths {
		//nolint:gosec // Read-only presence check of the user manager socket, never a cleanup target.
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

func matchesGeneratedUnit(cfg Config, binary string, unit removalFile, previousConfig bool) (bool, error) {
	match, err := matchesBinaryUnit(cfg, binary, unit, previousConfig)
	if err != nil || match {
		return match, err
	}
	// A download can replace the command link before reinstall. Conversely,
	// a retry after linking the command may still find the old public unit.
	command := filepath.Join(os.Getenv("HOME"), ".local", "bin", cfg.Name)
	switch binary {
	case command:
		return matchesBinaryUnit(cfg, privateBinary(command), unit, previousConfig)
	case privateBinary(command):
		return matchesBinaryUnit(cfg, command, unit, previousConfig)
	}
	return false, nil
}

func matchesBinaryUnit(cfg Config, binary string, unit removalFile, previousConfig bool) (bool, error) {
	// A legacy unit has a fixed size for a given installation. Check it
	// first so the modern renderer cannot change that compatibility contract.
	if match, err := unit.equals(legacyUnit(cfg, binary)); err != nil || match {
		return match, err
	}
	// One absolute Linux path appears twice, each byte escaping to at most
	// two bytes. The installer also writes a port of up to five digits.
	paths := resolvePaths(cfg, os.Getenv("HOME"), binary, nil)
	paths.plugins, paths.port = "", ""
	const maxOverrides = 4*unix.PathMax + 5
	if unit.info.Size() > int64(len(paths.render(cfg, binary))+maxOverrides) {
		return false, nil
	}
	data, err := unit.read()
	if err != nil {
		return false, err
	}
	return matchesInstalledUnit(string(data), cfg, binary, previousConfig), nil
}

func stopLinuxUnit(cfg Config, run commandRunner, unit removalFile) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("locate home: %w", err)
	}
	binary := filepath.Join(home, ".local", "bin", cfg.Name)
	matches, err := matchesGeneratedUnit(cfg, binary, unit, false)
	if err == nil && !matches {
		// The CLI can register its own executable under a published name.
		// Never take a candidate executable or deletion path from the unit.
		self, exeErr := os.Executable()
		if exeErr != nil {
			return fmt.Errorf("locate running executable: %w", exeErr)
		}
		if self != binary {
			matches, err = matchesGeneratedUnit(cfg, self, unit, false)
		}
	}
	if err != nil {
		return err
	}
	if !matches {
		return errors.New("unrecognized service unit, preserved")
	}
	name := cfg.Name + ".service"
	if _, stateErr := systemdState(run, name, unit.path); stateErr != nil {
		return stateErr
	}
	// Check again after contacting the manager, before disable can follow Also=.
	current, err := inspectFile(unit.path)
	if err != nil || current.info == nil || !unit.matches(current.info) {
		return errTargetChanged
	}
	disable := systemctlRun(run, "disable", name)
	stop := systemctlRun(run, actionStop, name)
	if stopErr := errors.Join(disable, stop); stopErr != nil {
		return stopErr
	}
	active, err := systemdState(run, name, unit.path)
	if err != nil {
		return err
	}
	if active != unitInactive {
		return errors.New("service shutdown not confirmed")
	}
	return nil
}

func systemdState(run commandRunner, name, unit string) (string, error) {
	out, err := run(
		systemctlCommand,
		"--user",
		"show",
		"--all",
		"--property=LoadState,FragmentPath,ActiveState,DropInPaths",
		name,
	)
	if err != nil {
		return "", fmt.Errorf("inspect service: %w", err)
	}
	props := make(map[string]string)
	for line := range strings.SplitSeq(string(out), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch key {
		case "LoadState", "FragmentPath", "ActiveState", "DropInPaths":
			if _, seen := props[key]; seen {
				return "", errors.New("ambiguous service state")
			}
			props[key] = value
		}
	}
	fragment, haveFragment := props["FragmentPath"]
	overrides, haveOverrides := props["DropInPaths"]
	active := props["ActiveState"]
	if unit == "" && (props["LoadState"] != "not-found" || active != unitInactive) {
		return "", ErrUnverifiedService
	}
	if !haveFragment || active == "" || !haveOverrides || overrides != "" || !matchesFragment(unit, fragment) {
		return "", errors.New("cannot verify active service unit")
	}
	return active, nil
}

// A manually launched daemon can outlive (or never have had) a user unit.
// Never kill processes by basename. Require the user to stop them first.
func checkProcesses(proc string, cfg Config) error {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return fmt.Errorf("cannot check daemon shutdown: %w", err)
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate running executable: %w", err)
	}
	for _, entry := range entries {
		pid, parseErr := strconv.Atoi(entry.Name())
		if parseErr != nil || pid == os.Getpid() {
			continue
		}
		path, linkErr := os.Readlink(filepath.Join(proc, entry.Name(), "exe"))
		if errors.Is(linkErr, os.ErrNotExist) {
			continue
		}
		if errors.Is(linkErr, os.ErrPermission) &&
			unrelatedProcess(filepath.Join(proc, entry.Name(), "status"), cfg, self) {
			continue
		}
		if linkErr != nil {
			return fmt.Errorf("check daemon shutdown: %w", linkErr)
		}
		path = strings.TrimSuffix(path, " (deleted)")
		// An external copy can still read the same profile. Never infer
		// independence from the image's location alone.
		if path == self || daemonImage(filepath.Base(path), cfg) {
			return errors.New("daemon may still be running, stop it before uninstalling")
		}
	}
	return nil
}

// A non-dumpable process can expose a root-owned proc directory even
// when it runs as the caller. Check the real, effective, saved and fs UIDs.
func unrelatedProcess(status string, cfg Config, self string) bool {
	//nolint:gosec // The kernel supplies the numeric PID under /proc.
	data, err := os.ReadFile(status)
	if err != nil {
		// Only a vanished process can be ignored without identity evidence.
		_, statErr := os.Stat(filepath.Dir(status))
		return errors.Is(statErr, os.ErrNotExist)
	}
	var name string
	for line := range strings.SplitSeq(string(data), "\n") {
		if value, ok := strings.CutPrefix(line, "Name:"); ok {
			name = strings.TrimSpace(value)
		}
		if ids, ok := strings.CutPrefix(line, "Uid:"); ok {
			fields := strings.Fields(ids)
			const uidCount = 4
			if len(fields) != uidCount {
				return false
			}
			mine := false
			for _, field := range fields {
				uid, parseErr := strconv.Atoi(field)
				if parseErr != nil || uid < 0 {
					return false
				}
				mine = mine || uid == os.Getuid() || uid == os.Geteuid()
			}
			return !mine || unrelatedName(name, cfg, self)
		}
	}
	return false
}

// Legacy releases keep their kernel image name. Name can be truncated,
// so any matching prefix must block removal.
func unrelatedName(name string, cfg Config, self string) bool {
	for _, image := range append(daemonImages(cfg), filepath.Base(self)) {
		if strings.HasPrefix(image, name) {
			return false
		}
	}
	return true
}

func renameExclusive(from int, old string, to int, newName string) error {
	if err := unix.Renameat2(from, old, to, newName, unix.RENAME_NOREPLACE); err != nil {
		return fmt.Errorf("exclusive rename: %w", err)
	}
	return nil
}

// Mount IDs distinguish bind mounts even on the same filesystem. Allow
// separately mounted homes, but never cross another mount below the profile.
func checkMount(parent, child *os.Root) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("locate profile: %w", err)
	}
	if home == child.Name() || strings.HasPrefix(home, child.Name()+"/") {
		return nil
	}
	before, err := mountID(parent)
	if err != nil {
		return err
	}
	after, err := mountID(child)
	if err != nil {
		return err
	}
	if before != after {
		return errors.New("refusing mounted removal directory")
	}
	return nil
}

func mountID(root *os.Root) (uint64, error) {
	dir, err := root.Open(".")
	if err != nil {
		return 0, fmt.Errorf("open mount: %w", err)
	}
	defer dir.Close()
	var st unix.Statx_t
	err = unix.Statx(unixFD(dir), "", unix.AT_EMPTY_PATH, unix.STATX_MNT_ID, &st)
	if err != nil || st.Mask&unix.STATX_MNT_ID == 0 {
		return 0, errors.New("cannot verify removal mount")
	}
	return st.Mnt_id, nil
}

func openTarget(dir *os.Root, name string) (*os.File, error) {
	parent, err := dir.Open(".")
	if err != nil {
		return nil, fmt.Errorf("open parent: %w", err)
	}
	defer parent.Close()
	fd, err := unix.Openat2(unixFD(parent), name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_XDEV | unix.RESOLVE_BENEATH,
	})
	if err != nil {
		return nil, fmt.Errorf("open verified file: %w", err)
	}
	if fd < 0 {
		return nil, fmt.Errorf("open verified file: %w", unix.EBADF)
	}
	return os.NewFile(uintptr(fd), name), nil
}
