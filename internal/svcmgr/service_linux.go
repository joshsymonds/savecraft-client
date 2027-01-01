//go:build !darwin && !windows

package svcmgr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
)

type unitPaths struct {
	home, config, data, cache, plugins, bin, port string
}

func xdgRoot(key, home, fallback string) string {
	if root := os.Getenv(key); filepath.IsAbs(root) {
		return filepath.Clean(root)
	}
	return filepath.Join(home, fallback)
}

func resolvePaths(cfg Config, home, exe string, vars map[string]string) unitPaths {
	data := xdgRoot("XDG_DATA_HOME", home, ".local/share")
	plugins := pluginmgr.DefaultCacheDir(cfg.AppName)
	// EnvironmentFile takes precedence over Environment in a systemd unit.
	if value, exists := vars["SAVECRAFT_CACHE_DIR"]; exists {
		// envfile.Read has already decoded the path, including quoted spaces.
		plugins = value
		if plugins == "" {
			plugins = filepath.Join(data, cfg.AppName, "plugins")
		}
	}
	return unitPaths{
		home: home, config: envfile.ConfigDir(cfg.AppName),
		data:    data,
		cache:   filepath.Join(xdgRoot("XDG_CACHE_HOME", home, ".cache"), cfg.AppName),
		plugins: strings.TrimRight(plugins, "/"), bin: filepath.Dir(exe), port: os.Getenv("SAVECRAFT_STATUS_PORT"),
	}
}

func unitWord(value string) string {
	if !strings.ContainsAny(value, " \t\\\"'") {
		return value
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
}

func literal(value string) string { return strings.ReplaceAll(value, "%", "%%") }

// Use %h only for the conventional paths, leaving user-provided percent signs literal.
func (p unitPaths) path(dir, fallback string) string {
	if dir == filepath.Join(p.home, fallback) {
		return "%h/" + fallback
	}
	return literal(dir)
}

// UnitFileContent renders a unit from the current process environment.
func UnitFileContent(cfg Config, exePath string) string {
	paths := resolvePaths(cfg, os.Getenv("HOME"), exePath, nil)
	return paths.serviceContent(cfg, paths.serviceImage(cfg, exePath))
}

// Atomic updates need a writable parent. Only the standard installed
// command can be relocated. Leave shared manual download locations read-only.
func (p unitPaths) serviceImage(cfg Config, exe string) string {
	if exe == filepath.Join(p.home, ".local", "bin", cfg.Name) && !dedicatedBin(exe) {
		return privateBinary(exe)
	}
	return exe
}

func (p unitPaths) serviceContent(cfg Config, exe string) string {
	p.bin = filepath.Dir(exe)
	if !dedicatedBin(exe) {
		p.bin = ""
	}
	return p.render(cfg, exe)
}

func dedicatedBin(exe string) bool {
	//nolint:gosec // Read-only inspection of the invoking executable's directory.
	dir, err := os.Open(filepath.Dir(exe))
	if err != nil {
		return os.IsNotExist(err)
	}
	defer dir.Close()
	// Two images with at most three updater files apiece.
	const maxEntries = 8
	entries, err := dir.ReadDir(maxEntries + 1)
	if err != nil {
		return errors.Is(err, io.EOF)
	}
	const tray = "savecraft-tray"
	daemon := filepath.Base(exe)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			return false
		}
		switch entry.Name() {
		case daemon, daemon + ".update.lock", daemon + ".next.exe", daemon + ".rollback.next.exe",
			tray, tray + ".update.lock", tray + ".next.exe", tray + ".rollback.next.exe":
		default:
			return false
		}
	}
	return true
}

func (p unitPaths) render(cfg Config, exe string) string {
	config := p.path(p.config, ".config/"+cfg.AppName)
	cache := p.path(p.cache, ".cache/"+cfg.AppName)
	var bin string
	if p.bin != "" {
		bin = " " + unitWord(literal(p.bin))
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, `[Unit]
Description=%s
After=network-online.target

[Service]
ExecStart=%s run
Restart=always
RestartSec=5
EnvironmentFile=-%s/env
`, literal(cfg.Description), unitWord(literal(exe)), config)
	// The login manager need not have inherited the installer's XDG environment.
	for _, pair := range []string{
		"XDG_CONFIG_HOME=" + filepath.Dir(p.config),
		"XDG_DATA_HOME=" + p.data,
		"XDG_CACHE_HOME=" + filepath.Dir(p.cache),
		"SAVECRAFT_CACHE_DIR=" + p.plugins,
		"SAVECRAFT_STATUS_PORT=" + p.port,
	} {
		fmt.Fprintf(&buf, "Environment=\"%s\"\n", strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(literal(pair)))
	}
	fmt.Fprintf(&buf, `
ProtectSystem=strict
ProtectHome=read-only
ReadWritePaths=%s %s%s
ReadWritePaths=%s
PrivateUsers=yes
NoNewPrivileges=yes
PrivateTmp=yes
RestrictAddressFamilies=AF_INET AF_INET6

[Install]
WantedBy=default.target
`, unitWord(config), unitWord(cache), bin, unitWord(literal(p.plugins)))
	return buf.String()
}

func unitFilePath(cfg Config) string {
	return filepath.Join(envfile.ConfigDir("systemd"), "user", cfg.Name+".service")
}

func (p unitPaths) publishService(cfg Config, exePath, unitPath string) error {
	image := p.serviceImage(cfg, exePath)
	if image != exePath {
		if err := installPrivateImage(cfg, exePath, image); err != nil {
			return fmt.Errorf("prepare private service image: %w", err)
		}
	}
	return publishUnit(unitPath, p.serviceContent(cfg, image))
}

func install(cfg Config, exePath string, run commandRunner) error {
	unitPath := unitFilePath(cfg)
	config := envfile.ConfigDir(cfg.AppName)
	if cfg.AppName == "" || filepath.Base(cfg.AppName) != cfg.AppName || cfg.AppName == "." || cfg.AppName == ".." ||
		!filepath.IsAbs(config) {
		return fmt.Errorf("invalid application directory %q", config)
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return fmt.Errorf("invalid home directory")
	}
	env := filepath.Join(config, "env")
	if protectErr := secureServiceConfig(home, cfg.AppName, env); protectErr != nil {
		return protectErr
	}
	vars, err := envfile.Read(env)
	if err != nil {
		return fmt.Errorf("read service configuration: %w", err)
	}
	paths := resolvePaths(cfg, home, exePath, vars)
	if prepareErr := paths.prepare(cfg, exePath, unitPath); prepareErr != nil {
		return prepareErr
	}
	login := loginUnit(home, unitPath)
	if checkErr := checkLoginUnit(cfg, login, unitPath, exePath); checkErr != nil {
		return checkErr
	}
	if publishErr := paths.publishService(cfg, exePath, unitPath); publishErr != nil {
		return publishErr
	}
	if linkErr := linkLoginUnit(cfg, login, unitPath, exePath, run); linkErr != nil {
		return linkErr
	}
	if reloadErr := systemctlRun(run, "daemon-reload"); reloadErr != nil {
		return reloadErr
	}
	return systemctlRun(run, "enable", cfg.Name+".service")
}

func secureServiceConfig(home, appName, env string) error {
	legacy := filepath.Join(home, ".config", appName, "env")
	for _, file := range []string{legacy, env} {
		if pathErr := checkDirectory(filepath.Dir(file)); pathErr != nil {
			return pathErr
		}
		if secureErr := envfile.Secure(file); secureErr != nil {
			return fmt.Errorf("secure configuration: %w", secureErr)
		}
	}
	return nil
}

// Validate every writable mount before creating anything beneath it. Checking
// only the leaf misses redirects through an existing parent of a new path.
func checkDirectory(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || strings.ContainsAny(dir, "\r\n") {
		return fmt.Errorf("expected clean absolute directory: %q", dir)
	}
	for current := dir; current != "/"; current = filepath.Dir(current) {
		fi, err := os.Lstat(current)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect service path: %w", err)
		}
		if !fi.IsDir() {
			return fmt.Errorf("unexpected service path type: %s", current)
		}
	}
	return nil
}

func (p unitPaths) prepare(cfg Config, exe, unit string) error {
	if strings.ContainsAny(exe+p.port+cfg.Description, "\r\n") {
		return fmt.Errorf("invalid newline in unit setting")
	}
	data := filepath.Join(p.data, cfg.AppName)
	updates := filepath.Join(p.plugins, "updates")
	dirs := []string{p.config, p.cache, data, p.bin, filepath.Dir(unit), p.plugins, updates}
	for _, dir := range dirs {
		if err := checkDirectory(dir); err != nil {
			return err
		}
	}
	if err := pluginmgr.CheckServiceCache(p.plugins, filepath.Join(data, "plugins")); err != nil {
		return fmt.Errorf("check service path: %w", err)
	}
	for _, root := range []string{p.config, p.cache, p.bin, data} {
		if rel, err := filepath.Rel(p.plugins, root); err != nil || filepath.IsLocal(rel) {
			return fmt.Errorf("SAVECRAFT_CACHE_DIR overlaps %s", root)
		}
	}
	for _, writable := range []string{p.plugins, p.cache, p.config, p.bin} {
		for _, root := range []string{p.home, filepath.Dir(p.config), filepath.Dir(p.cache), p.data, filepath.Dir(unit)} {
			rel, err := filepath.Rel(writable, root)
			if err != nil || filepath.IsLocal(rel) {
				return fmt.Errorf("service requires a dedicated writable directory: %s", writable)
			}
		}
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return fmt.Errorf("create service path: %w", err)
		}
	}
	return nil
}

// Rename over the destination so reinstalling never follows an old unit link.
func publishUnit(unit, content string) error {
	file, err := os.CreateTemp(filepath.Dir(unit), ".unit-*")
	if err != nil {
		return fmt.Errorf("stage unit: %w", err)
	}
	//nolint:errcheck // Best-effort cleanup after rename or failed publication.
	defer os.Remove(file.Name())
	_, err = file.WriteString(content)
	closeErr := file.Close()
	if err != nil {
		return fmt.Errorf("write unit: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("close unit: %w", closeErr)
	}
	if err = os.Rename(file.Name(), unit); err != nil {
		return fmt.Errorf("publish unit: %w", err)
	}
	return nil
}

func loginUnit(home, unit string) string {
	return filepath.Join(home, ".config/systemd/user", filepath.Base(unit))
}

func wantsUnit(unit string) string {
	return filepath.Join(filepath.Dir(unit), "default.target.wants", filepath.Base(unit))
}

func checkUnitFile(cfg Config, path, exe string, previousConfig bool) error {
	file, err := inspectFile(path)
	if err != nil {
		return fmt.Errorf("inspect previous unit at %s: %w", path, err)
	}
	if file.info == nil {
		return nil
	}
	match, err := matchesGeneratedUnit(cfg, exe, file, previousConfig)
	if err != nil {
		return fmt.Errorf("verify previous unit: %w", err)
	}
	if !match {
		return fmt.Errorf("unexpected previous unit at %s, inspect it before reinstalling", path)
	}
	return nil
}

// Check both locations before publishing either. A matching ExecStart alone
// does not establish ownership of a user-edited service.
func checkLoginUnit(cfg Config, login, unit, exe string) error {
	if err := checkUnitFile(cfg, unit, exe, false); err != nil {
		return err
	}
	if err := checkDirectory(filepath.Dir(wantsUnit(login))); err != nil {
		return err
	}
	for _, path := range []string{login, wantsUnit(login)} {
		if path == unit {
			continue
		}
		if err := checkPreviousUnit(cfg, path, login, unit, exe); err != nil {
			return err
		}
	}
	return nil
}

func checkPreviousUnit(cfg Config, path, login, unit, exe string) error {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect previous unit: %w", err)
	}
	if path == login && fi.Mode().IsRegular() {
		return checkUnitFile(cfg, login, exe, true)
	}
	target, err := os.Readlink(path)
	if err != nil {
		return fmt.Errorf("inspect previous link at %s: %w", path, err)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(path), target)
	}
	if target != unit && (path != wantsUnit(login) || target != login) {
		return fmt.Errorf("unexpected previous link at %s, inspect it before reinstalling", path)
	}
	return nil
}

// A manager started before the shell may search only ~/.config. Replace the
// pre-XDG unit and enablement there so both managers see the same executable.
func linkLoginUnit(cfg Config, login, unit, exe string, run commandRunner) error {
	if login == unit {
		return nil
	}
	dir := filepath.Dir(wantsUnit(login))
	// If the current manager already searches the new root, retire legacy
	// enablement during migration. Never leave a separately runnable copy.
	search, queryErr := run(systemctlCommand, "--user", "show", "--property=UnitPath", "--value")
	if queryErr != nil {
		return fmt.Errorf("query user manager unit path: %w", queryErr)
	}
	if err := checkLoginUnit(cfg, login, unit, exe); err != nil {
		return err
	}
	if strings.Contains(" "+strings.TrimSpace(string(search))+" ", " "+filepath.Dir(unit)+" ") {
		for _, old := range []string{wantsUnit(login), login} {
			if err := os.Remove(old); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("retire previous unit: %w", err)
			}
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create login directory: %w", err)
	}
	stage, err := os.MkdirTemp(filepath.Dir(login), ".unit-*")
	if err != nil {
		return fmt.Errorf("stage login links: %w", err)
	}
	//nolint:errcheck // Best-effort cleanup of the private staging directory.
	defer os.RemoveAll(stage)
	tmp := filepath.Join(stage, "link")
	for _, path := range []string{login, wantsUnit(login)} {
		if err = os.Symlink(unit, tmp); err != nil {
			return fmt.Errorf("create login link: %w", err)
		}
		if err = os.Rename(tmp, path); err != nil {
			return fmt.Errorf("publish login link: %w", err)
		}
	}
	return nil
}

func serviceStart(cfg Config, run commandRunner) error {
	return systemctlRun(run, "start", cfg.Name+".service")
}

func serviceStop(cfg Config, run commandRunner) error {
	err := systemctlRun(run, actionStop, cfg.Name+".service")
	if err == nil {
		return nil
	}
	// Manual installations can have neither a unit nor a user manager.
	// Never mask a failed stop of an installed service with an API request.
	unit := unitFilePath(cfg)
	for _, path := range []string{unit, loginUnit(os.Getenv("HOME"), unit)} {
		if _, statErr := os.Lstat(path); !os.IsNotExist(statErr) {
			return err
		}
	}
	return errors.Join(ErrNoUserUnit, err)
}

func serviceRestart(cfg Config, run commandRunner) error {
	return systemctlRun(run, actionRestart, cfg.Name+".service")
}

func systemctlRun(run commandRunner, args ...string) error {
	fullArgs := append([]string{"--user"}, args...)

	out, err := run(systemctlCommand, fullArgs...)
	if err != nil {
		return fmt.Errorf("systemctl %s: %s: %w", strings.Join(args, " "), strings.TrimSpace(string(out)), err)
	}

	return nil
}
