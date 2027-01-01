package svcmgr

import (
	"os"
	"path/filepath"
	"strings"
)

// Only two installer settings can differ in the next shell. Recover them
// solely for byte-for-byte comparison. Neither value selects cleanup targets,
// the unit path, the executable, or the service to stop.
func matchesInstalledUnit(contents string, cfg Config, binary string, previousConfig bool) bool {
	paths := resolvePaths(cfg, os.Getenv("HOME"), binary, nil)
	unescape := strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%")
	for line := range strings.SplitSeq(contents, "\n") {
		pair, ok := strings.CutPrefix(line, `Environment="`)
		if !ok {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		value = strings.TrimSuffix(value, `"`)
		switch key {
		case "SAVECRAFT_CACHE_DIR":
			paths.plugins = unescape.Replace(value)
		case "SAVECRAFT_STATUS_PORT":
			paths.port = value
		}
	}
	if !filepath.IsAbs(paths.plugins) || filepath.Clean(paths.plugins) != paths.plugins ||
		paths.plugins == "/" || paths.plugins == paths.home || strings.ContainsAny(paths.plugins, "\r\n") ||
		strings.Trim(paths.port, "0123456789") != "" {
		return false
	}
	if match := paths.matchesLayout(contents, cfg, binary); match || !previousConfig {
		return match
	}
	// The old login unit used ~/.config. The cache may have moved
	// from its default at the same time or retained a custom location.
	paths.config = filepath.Join(paths.home, ".config", cfg.AppName)
	if paths.matchesLayout(contents, cfg, binary) {
		return true
	}
	paths.cache = filepath.Join(paths.home, ".cache", cfg.AppName)
	return paths.matchesLayout(contents, cfg, binary)
}

// Directory contents may have changed since registration. Compare both
// exact generated layouts without inspecting or trusting the current siblings.
func (p unitPaths) matchesLayout(contents string, cfg Config, binary string) bool {
	if contents == p.render(cfg, binary) {
		return true
	}
	p.bin = ""
	return contents == p.render(cfg, binary)
}

// Keep the exact pre-XDG unit output for existing user installations.
func legacyUnit(cfg Config, exePath string) string {
	configDir := filepath.Join("%h", ".config", cfg.AppName)
	cacheDir := filepath.Join("%h", ".cache", cfg.AppName)
	binDir := filepath.Dir(exePath)

	// Use %h (systemd specifier for $HOME) for portability in user units.
	var buf strings.Builder

	buf.WriteString("[Unit]\n")
	buf.WriteString("Description=" + cfg.Description + "\n")
	buf.WriteString("After=network-online.target\n")
	buf.WriteString("\n")

	buf.WriteString("[Service]\n")
	buf.WriteString("ExecStart=" + exePath + " run\n")
	buf.WriteString("Restart=always\n")
	buf.WriteString("RestartSec=5\n")
	buf.WriteString("EnvironmentFile=-" + configDir + "/env\n")
	buf.WriteString("\n")

	buf.WriteString("ProtectSystem=strict\n")
	buf.WriteString("ReadWritePaths=" + configDir + " " + cacheDir + " " + binDir + "\n")
	buf.WriteString("\n")

	buf.WriteString("NoNewPrivileges=yes\n")
	buf.WriteString("PrivateTmp=yes\n")
	buf.WriteString("\n")

	buf.WriteString("RestrictAddressFamilies=AF_INET AF_INET6\n")
	buf.WriteString("\n")

	buf.WriteString("[Install]\n")
	buf.WriteString("WantedBy=default.target\n")

	return buf.String()
}
