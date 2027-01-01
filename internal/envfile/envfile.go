// Package envfile reads and writes KEY=VALUE environment files
// used by the savecraft daemon for configuration persistence.
package envfile

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

const cacheDirKey = "SAVECRAFT_CACHE_DIR"

// Decode the single-line path and port settings shared with install.sh.
// Only double-quoted Linux cache paths use systemd EnvironmentFile escapes.
func decodeSetting(key, value string) string {
	value = strings.TrimSpace(value)
	if len(value) < 2 || (value[0] != '"' && value[0] != '\'') || value[0] != value[len(value)-1] {
		return value
	}
	inner := value[1 : len(value)-1]
	if runtime.GOOS == "linux" && key == cacheDirKey && value[0] == '"' {
		return strings.NewReplacer(`\\`, `\`, `\"`, `"`, `\$`, `$`, "\\`", "`").Replace(inner)
	}
	return inner
}

func encodeSetting(key, value string) string {
	if runtime.GOOS == "linux" && key == cacheDirKey &&
		(strings.TrimSpace(value) != value || strings.ContainsAny(value, `\"`)) {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value) + `"`
	}
	return value
}

// Read parses a KEY=VALUE file into a map. Comments (lines starting with #)
// and blank lines are skipped. Returns an empty map if the file does not exist.
func Read(path string) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return make(map[string]string), nil
		}

		return nil, fmt.Errorf("open env file: %w", err)
	}
	defer file.Close()

	vars := make(map[string]string)
	scanner := bufio.NewScanner(file)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}

		// Match the installer for path and port assignments. Preserve
		// unrelated values verbatim across credential rewrites.
		if key == cacheDirKey || key == "SAVECRAFT_STATUS_PORT" {
			value = decodeSetting(key, value)
		}
		vars[key] = value
	}

	if scanErr := scanner.Err(); scanErr != nil {
		return nil, fmt.Errorf("read env file: %w", scanErr)
	}

	return vars, nil
}

// Secure repairs permissions on an existing application-owned directory
// and env file, including when credentials are reused without a rewrite.
// Never follow a redirected final path to chmod an unrelated file.
func Secure(path string) error {
	for _, target := range []struct {
		name string
		mode fs.FileMode
	}{{filepath.Dir(path), 0700}, {path, 0600}} {
		info, err := os.Lstat(target.name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect configuration: %w", err)
		}
		if (target.mode == 0700 && !info.IsDir()) || (target.mode == 0600 && !info.Mode().IsRegular()) {
			return fmt.Errorf("unexpected configuration path type: %s", target.name)
		}
		if target.mode == 0600 && sharedFile(info) {
			return fmt.Errorf("refusing hard-linked configuration: %s", target.name)
		}
		// On Windows the new file inherits the profile directory ACL.
		if runtime.GOOS != "windows" && info.Mode().Perm() != target.mode {
			if chmodErr := os.Chmod(target.name, target.mode); chmodErr != nil {
				return fmt.Errorf("secure configuration: %w", chmodErr)
			}
		}
	}
	return nil
}

// LockRegistration serializes competing setup and daemon registrations
// from the final identity check through atomic publication. Close to release.
func LockRegistration(path string) (*os.File, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create profile directory: %w", err)
	}
	if err := Secure(path); err != nil {
		return nil, err
	}
	return lockDirectory(dir)
}

// Write persists key=value pairs to the given path, creating parent
// directories as needed. The file is written with 0600 permissions
// since it may contain authentication tokens.
func Write(path string, vars map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}

	if err := Secure(path); err != nil {
		return err
	}

	keys := make([]string, 0, len(vars))
	for key := range vars {
		if key == "" || strings.ContainsAny(key, "=\r\n\x00") || strings.ContainsAny(vars[key], "\r\n\x00") {
			return errors.New("invalid environment entry")
		}
		keys = append(keys, key)
	}

	slices.Sort(keys)

	var builder strings.Builder

	builder.WriteString("# Daemon configuration\n\n")

	for _, key := range keys {
		builder.WriteString(key)
		builder.WriteByte('=')
		builder.WriteString(encodeSetting(key, vars[key]))
		builder.WriteByte('\n')
	}

	return replace(path, builder.String(), os.Rename)
}

// Stage on the same filesystem. A failed write, sync, close or rename leaves
// the prior file intact and the temporary file is never world-readable.
func replace(path, content string, rename func(string, string) error) error {
	staged, err := os.CreateTemp(filepath.Dir(path), ".env-*")
	if err != nil {
		return fmt.Errorf("stage env file: %w", err)
	}
	if _, err = staged.WriteString(content); err == nil {
		err = staged.Sync()
	}
	closeErr := staged.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return errors.Join(fmt.Errorf("write env file: %w", err), os.Remove(staged.Name()))
	}
	if err = rename(staged.Name(), path); err != nil {
		return errors.Join(fmt.Errorf("replace env file: %w", err), os.Remove(staged.Name()))
	}
	return nil
}

// EnvFilePath returns the full path to the daemon's env file.
// The appName determines the config directory (e.g. "savecraft" or "savecraft-staging").
func EnvFilePath(appName string) string {
	return filepath.Join(ConfigDir(appName), "env")
}

// ChildEnvironment keeps environment-only installations working. Once
// registered on disk, a long-lived tray must let each daemon reload the
// current identity, even when setup started the tray before re-registration.
func ChildEnvironment(path string) ([]string, error) {
	vars, err := Read(path)
	if err != nil {
		return nil, err
	}
	env := os.Environ()
	if vars["SAVECRAFT_AUTH_TOKEN"] == "" {
		return env, nil
	}
	return slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "SAVECRAFT_AUTH_TOKEN", "SAVECRAFT_SOURCE_UUID", "SAVECRAFT_REGISTRATION_ID", "SAVECRAFT_SETUP_LINK":
			return true
		}
		return false
	}), nil
}
