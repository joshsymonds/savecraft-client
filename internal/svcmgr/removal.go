package svcmgr

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/appname"
	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

// ErrRemovalPending means the installed CLI must exit before MSI can proceed.
var ErrRemovalPending = errors.New("MSI removal pending")

// ErrMSIUpgradeRequired means the installed package does not confirm safe,
// path-scoped removal. The CLI must explain how to proceed.
var ErrMSIUpgradeRequired = errors.New("cannot confirm scoped removal for this MSI")

// ErrUnverifiedService means the current login cannot establish which Linux
// service owns the installation.
var ErrUnverifiedService = errors.New("cannot verify the installed user service")

// RemovalReportError carries a safe status location if stdout was unavailable.
type RemovalReportError struct {
	location string
	cause    error
}

func (e *RemovalReportError) Error() string { return "Removal pending. Final status: " + e.location }
func (e *RemovalReportError) Unwrap() error { return e.cause }

// ResolveUninstallPaths derives installation locations without consulting the
// runtime plugin cache. In particular, its parent is never an ownership signal.
func ResolveUninstallPaths(app string) (UninstallPaths, error) {
	if app != "savecraft" && app != stagingApp {
		return UninstallPaths{}, errors.New("unknown installation identity")
	}
	home, err := os.UserHomeDir()
	if err != nil || !safeBase(home) {
		return UninstallPaths{}, errors.New("invalid home directory")
	}
	paths := UninstallPaths{ConfigDir: envfile.ConfigDir(app)}
	if runtime.GOOS == "darwin" {
		paths.DataDir = paths.ConfigDir
		return paths, nil
	}
	if windowsHost {
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			base = filepath.Join(home, "AppData", "Local")
		}
		if !safeBase(base) || (os.Getenv("APPDATA") != "" && !safeBase(os.Getenv("APPDATA"))) {
			return UninstallPaths{}, errors.New("invalid application data directory")
		}
		paths.DataDir = filepath.Join(base, appname.TitleName(app))
		return paths, nil
	}
	return xdgRemovalPaths(paths, home, app)
}

func xdgRemovalPaths(paths UninstallPaths, home, app string) (UninstallPaths, error) {
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME"} {
		base := os.Getenv(key)
		if base != "" && (strings.Contains(base+"/", "/../") || !safeBase(filepath.Clean(base))) {
			return UninstallPaths{}, fmt.Errorf("unsafe %s", key)
		}
	}
	data := os.Getenv("XDG_DATA_HOME")
	if data == "" {
		data = filepath.Join(home, ".local", "share")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return UninstallPaths{}, fmt.Errorf("resolve cache: %w", err)
	}
	paths.CacheDir = filepath.Join(cache, app)
	paths.DataDir = filepath.Join(data, app)
	exe, err := os.Executable()
	if err != nil {
		return UninstallPaths{}, fmt.Errorf("resolve executable: %w", err)
	}
	command := filepath.Join(home, ".local", "bin", appname.BinaryName(app))
	if exe == command || exe == privateBinary(command) {
		paths.Binary = exe
	}
	return paths, nil
}

// Keep the installed command on PATH when its directory is shared.
func privateBinary(command string) string {
	name := filepath.Base(command)
	return filepath.Join(filepath.Dir(command), "."+name, name)
}

func safeBase(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && filepath.Dir(path) != path
}

// Walk one component at a time. Reject links even when their destinations
// happen to be inside the tree. Pin the parent for subsequent file operations.
func openDirectory(path string) (*os.Root, error) {
	if !safeBase(path) {
		return nil, errors.New("ambiguous removal directory")
	}
	volume := filepath.VolumeName(path) + string(filepath.Separator)
	root, openErr := os.OpenRoot(volume)
	if openErr != nil {
		return nil, fmt.Errorf("open volume: %w", openErr)
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, volume), string(filepath.Separator)) {
		info, err := root.Lstat(part)
		if err != nil {
			closeDirectory(root)
			return nil, fmt.Errorf("inspect directory component: %w", err)
		}
		if !info.IsDir() || redirected(info) {
			closeDirectory(root)
			return nil, errors.New("refusing redirected removal directory")
		}
		next, err := root.OpenRoot(part)
		if err == nil {
			if mountErr := checkMount(root, next); mountErr != nil {
				closeDirectory(root)
				closeDirectory(next)
				return nil, mountErr
			}
		}
		closeDirectory(root)
		if err != nil {
			return nil, fmt.Errorf("inspect directory component: %w", err)
		}
		actual, err := next.Stat(".")
		if err != nil || !os.SameFile(info, actual) {
			closeDirectory(next)
			return nil, errors.New("removal directory changed")
		}
		root = next
	}
	return root, nil
}

func closeDirectory(dir *os.Root) {
	_ = dir.Close() //nolint:errcheck // Directory handles are read-only.
}

var errTargetChanged = errors.New("removal target changed")
var errNonRegular = errors.New("refusing non-regular removal target")

type removalFile struct {
	path string
	info os.FileInfo
}

func inspectFile(path string) (removalFile, error) {
	dir, err := openDirectory(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return removalFile{}, nil
	}
	if err != nil {
		return removalFile{}, err
	}
	defer closeDirectory(dir)
	info, err := dir.Lstat(filepath.Base(path))
	if errors.Is(err, os.ErrNotExist) {
		return removalFile{}, nil
	}
	if err != nil {
		return removalFile{}, fmt.Errorf("inspect removal target: %w", err)
	}
	if !info.Mode().IsRegular() || redirected(info) {
		return removalFile{}, errNonRegular
	}
	return removalFile{path, info}, nil
}

func (f removalFile) matches(info os.FileInfo) bool {
	// Only verified Linux login and command links are planned as symlinks.
	return os.SameFile(info, f.info) && info.Mode().Type() == f.info.Mode().Type() &&
		(!redirected(info) || f.info.Mode()&os.ModeSymlink != 0) &&
		(info.IsDir() || (info.Size() == f.info.Size() && info.ModTime().Equal(f.info.ModTime())))
}

func (f removalFile) open() (*os.File, error) {
	dir, err := openDirectory(filepath.Dir(f.path))
	if err != nil {
		return nil, err
	}
	defer closeDirectory(dir)
	file, err := openTarget(dir, filepath.Base(f.path))
	if err != nil {
		return nil, fmt.Errorf("open removal target: %w", err)
	}
	info, err := file.Stat()
	if err != nil || !f.matches(info) {
		_ = file.Close()
		return nil, errors.New("file changed during removal planning")
	}
	return file, nil
}

func (f removalFile) read() ([]byte, error) {
	file, err := f.open()
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, f.info.Size()))
	if err != nil {
		return nil, fmt.Errorf("read removal target: %w", err)
	}
	return data, nil
}

// Only read a unit or plist if its length matches the generated file.
func (f removalFile) equals(expected string) (bool, error) {
	if f.info.Size() != int64(len(expected)) {
		return false, nil
	}
	data, err := f.read()
	return string(data) == expected, err
}

func (f removalFile) remove() error {
	dir, err := openDirectory(filepath.Dir(f.path))
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	name := filepath.Base(f.path)
	if err = f.checkRemovalTarget(dir, name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return f.removeVerified(dir, name)
}

func (f removalFile) checkRemovalTarget(dir *os.Root, name string) error {
	info, err := dir.Lstat(name)
	if err != nil {
		return fmt.Errorf("recheck removal target: %w", err)
	}
	if !f.matches(info) {
		return &os.PathError{Op: "remove", Path: f.path, Err: errTargetChanged}
	}
	return nil
}

type removalPlan struct {
	config       removalFile
	binary       removalFile
	files        []removalFile
	dirs         []removalFile
	vars         map[string]string
	skippedCache bool
	sharedConfig bool
	linkedConfig bool
}

// Only prune empty directories that contained an identified file.
func (plan *removalPlan) prune(path string) error {
	dir, err := openDirectory(path)
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	info, err := dir.Stat(".")
	if err != nil {
		return fmt.Errorf("inspect directory: %w", err)
	}
	plan.dirs = append(plan.dirs, removalFile{path, info})
	return nil
}

func planRemoval(paths UninstallPaths) (*removalPlan, error) {
	return planRemovalWithKey(paths, signing.PublicKey())
}

func planRemovalWithKey(paths UninstallPaths, key ed25519.PublicKey) (*removalPlan, error) {
	plan := &removalPlan{}
	for _, path := range []string{paths.ConfigDir, paths.DataDir} {
		if path == "" {
			continue
		}
		dir, err := openDirectory(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		closeDirectory(dir)
	}
	if err := plan.addConfig(paths.ConfigDir); err != nil {
		return nil, err
	}
	if err := plan.addPlugins(filepath.Join(paths.DataDir, "plugins"), key); err != nil {
		return nil, err
	}
	if paths.Binary != "" {
		if err := plan.addBinary(paths.Binary); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

func (plan *removalPlan) addBinary(path string) error {
	binary, err := inspectFile(path)
	if err != nil || binary.info == nil {
		return err
	}
	running, err := os.Stat("/proc/self/exe")
	if err != nil || !os.SameFile(binary.info, running) {
		return errors.New("installed binary changed")
	}
	plan.binary = binary
	return nil
}

func inspectConfig(dir string) (removalFile, bool, error) {
	env, err := inspectFile(filepath.Join(dir, "env"))
	if err != nil || env.info == nil {
		return env, false, err
	}
	linked, err := env.linkedConfig()
	return env, linked, err
}

func (plan *removalPlan) addConfig(dir string) error {
	env, linked, err := inspectConfig(dir)
	if err != nil || env.info == nil {
		return err
	}
	plan.config = env
	// Another profile may own the registration. Don't read or use its credentials.
	plan.linkedConfig = linked
	if plan.linkedConfig {
		plan.sharedConfig = true
		return nil
	}
	file, err := env.open()
	if err != nil {
		return err
	}
	defer file.Close()
	vars, shared, err := readRemovalConfig(file, env.info.Size())
	if err != nil {
		return err
	}
	plan.vars = vars
	if shared {
		// Neither the file nor its parent belongs in the deletion plan.
		plan.sharedConfig = true
		return nil
	}
	plan.files = append(plan.files, env)
	return plan.prune(dir)
}

const (
	removalAuthKey    = "SAVECRAFT_AUTH_TOKEN"
	removalServer     = "SAVECRAFT_SERVER_URL"
	removalSource     = "SAVECRAFT_SOURCE_UUID"
	removalGeneration = "SAVECRAFT_REGISTRATION_ID"
)

// The installer template identifies a dedicated env, but only a registration
// written by setup can justify proceeding with a shared file. Older writers
// did not include a registration generation.
func readRemovalConfig(file io.Reader, size int64) (map[string]string, bool, error) {
	input := &io.LimitedReader{R: file, N: size}
	scanner := bufio.NewScanner(input)
	fields := make(map[string]string)
	var header string
	var shared bool
	for first := true; scanner.Scan(); first = false {
		line := scanner.Text()
		if first {
			header = line
		}
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		other, err := readRemovalSetting(line, fields)
		if err != nil {
			return nil, false, err
		}
		shared = shared || other
	}
	if scanner.Err() != nil || input.N != 0 {
		return nil, false, errors.New("cannot verify configuration file, preserved")
	}
	if shared && (header != "# Daemon configuration" || !completeRegistration(fields)) {
		return nil, false, errors.New("unverified shared configuration file, preserved")
	}
	if fields[removalAuthKey] == "" && fields[removalServer] == "" && header != "# Savecraft Daemon configuration" {
		return nil, false, errors.New("unrecognized configuration file, preserved")
	}
	delete(fields, removalSource)
	delete(fields, removalGeneration)
	return fields, shared, nil
}

// Match envfile.Read's line bound, without retaining arbitrary settings.
// Report whether this line belongs to another application.
func readRemovalSetting(line string, fields map[string]string) (bool, error) {
	key, value, ok := strings.Cut(line, "=")
	if !ok || key == "" || strings.TrimSpace(key) != key || strings.ContainsAny(line, "\r\x00") {
		return false, errors.New("malformed configuration file, preserved")
	}
	switch key {
	case removalAuthKey, removalServer, removalSource, removalGeneration:
		if _, duplicate := fields[key]; duplicate {
			return false, errors.New("ambiguous registration, preserved")
		}
		fields[key] = value
	}
	return !strings.HasPrefix(key, "SAVECRAFT_"), nil
}

func completeRegistration(fields map[string]string) bool {
	for _, value := range fields {
		if value == "" || strings.ContainsAny(value, " \t") {
			return false
		}
	}
	if fields[removalAuthKey] == "" || fields[removalSource] == "" {
		return false
	}
	server, err := url.Parse(fields[removalServer])
	if err != nil || server.Hostname() == "" || server.User != nil || server.Fragment != "" || server.RawQuery != "" {
		return false
	}
	switch server.Scheme {
	case "https", "wss":
		return true
	case "http", "ws":
		// The CLI still enforces explicit dev mode before contacting loopback.
		return server.Hostname() == "localhost" || net.ParseIP(server.Hostname()).IsLoopback()
	default:
		return false
	}
}

// Only a signed parser identifies a cache entry. Other files in the same
// directory, incomplete caches and custom cache locations are left alone.
func (plan *removalPlan) addPlugins(path string, key ed25519.PublicKey) error {
	dir, err := openDirectory(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer closeDirectory(dir)
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return fmt.Errorf("list cached plugins: %w", err)
	}
	found := false
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		game := filepath.Join(path, entry.Name())
		files, skipped, inspectErr := signedPluginFiles(game, key)
		plan.skippedCache = plan.skippedCache || skipped
		if inspectErr != nil {
			return inspectErr
		}
		if len(files) == 0 {
			continue
		}
		plan.files = append(plan.files, files...)
		found = true
		if pruneErr := plan.prune(game); pruneErr != nil {
			return pruneErr
		}
	}
	if found {
		return errors.Join(plan.prune(path), plan.prune(filepath.Dir(path)))
	}
	return nil
}

// Uninstall resolves the installation once and deregisters only under a
// shutdown guard. Callers cannot nominate cleanup targets.
func Uninstall(
	ctx context.Context,
	cfg Config,
	out io.Writer,
	deregister func(map[string]string),
	noService bool,
) error {
	system := removalSystem{run: removalRunner(ctx), proc: "/proc", runDir: "/run", noService: noService}
	return doUninstall(cfg, out, system, deregister)
}

const windowsHost = runtime.GOOS == "windows"

func removalRunner(parent context.Context) commandRunner {
	return func(name string, args ...string) ([]byte, error) {
		if name != systemctlCommand {
			ctx := parent
			if windowsHost {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(parent, 5*time.Minute)
				defer cancel()
			}
			//nolint:gosec // Platform backends supply system executable paths.
			cmd := exec.CommandContext(ctx, name, args...)
			if windowsHost {
				cmd.WaitDelay = time.Second
			}
			out, err := cmd.CombinedOutput()
			return out, errors.Join(err, ctx.Err())
		}
		return runSystemctl(parent, args...)
	}
}

// The longer allowance lets systemd complete its normal stop timeout.
// Limit inherited pipe waits as well as the lifetime of systemctl itself.
func runSystemctl(parent context.Context, args ...string) ([]byte, error) {
	const stopTimeout = 90 * time.Second
	timeout := 10 * time.Second
	if len(args) > 1 && (args[1] == actionStop || args[1] == actionRestart) {
		timeout = stopTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	//nolint:gosec // Service name and systemctl operations are validated internally.
	cmd := exec.CommandContext(ctx, systemctlCommand, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return out, errors.Join(err, ctx.Err())
}

type removalSystem struct {
	run       commandRunner
	proc      string
	runDir    string
	noService bool
}

func doUninstall(cfg Config, out io.Writer, system removalSystem, afterStop func(map[string]string)) error {
	paths, err := ResolveUninstallPaths(cfg.AppName)
	if err != nil {
		return err
	}
	if cfg.Name != appname.BinaryName(cfg.AppName) {
		return errors.New("unverified service name")
	}
	return uninstallPlatform(cfg, paths, out, system, func(plan *removalPlan, recheck func() error) error {
		if plan.sharedConfig {
			fmt.Fprintln(out, "Shared configuration and local credentials remain. Review them before reinstalling.")
		}
		if plan.skippedCache {
			fmt.Fprintln(out, "Some plugin cache entries could not be verified and were preserved.")
		}
		// Shutdown can publish a new registration or share it with another profile.
		// Check even shared profiles, which are never scheduled for deletion.
		current, linked, inspectErr := inspectConfig(paths.ConfigDir)
		if inspectErr != nil {
			return inspectErr
		}
		if linked != plan.linkedConfig || (plan.config.info == nil) != (current.info == nil) ||
			(current.info != nil && !plan.config.matches(current.info)) {
			return errTargetChanged
		}
		if afterStop != nil && !plan.linkedConfig {
			afterStop(plan.vars)
		}
		if checkErr := recheck(); checkErr != nil {
			return checkErr
		}
		return plan.cleanup()
	})
}

type finishRemoval func(plan *removalPlan, recheck func() error) error

func (plan *removalPlan) cleanup() error {
	var errs []error
	for _, file := range plan.files {
		if err := file.remove(); err != nil {
			errs = append(errs, fmt.Errorf("remove %s: %w", filepath.Base(file.path), err))
		}
	}
	for _, dir := range plan.dirs {
		err := dir.remove()
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
