package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const configCacheFile = "config_cache.json"

// defaultConfigDir returns the default config cache directory.
// Uses os.UserConfigDir()/savecraft.
func defaultConfigDir() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "savecraft")
}

// Never infer enrollment from an unscoped legacy cache. The server
// supplies a fresh ConfigUpdate after registration.
type enrollment struct {
	SourceUUID string                `json:"sourceUuid"`
	Games      map[string]GameConfig `json:"games"`
}

func saveConfigCache(configDir, source string, games map[string]GameConfig) error {
	if configDir == "" || source == "" {
		return nil
	}
	data, err := json.MarshalIndent(enrollment{source, games}, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	return writeCache(configDir, configCacheFile, data)
}

func writeCache(configDir, name string, data []byte) error {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	// Replace the cache entry without truncating a save that shares its inode.
	staged, err := os.CreateTemp(configDir, ".config-cache-*")
	if err != nil {
		return fmt.Errorf("stage config cache: %w", err)
	}
	_, writeErr := staged.Write(data)
	if err = errors.Join(writeErr, staged.Close()); err == nil {
		err = os.Rename(staged.Name(), filepath.Join(configDir, name))
	}
	if err != nil {
		return errors.Join(fmt.Errorf("write config cache: %w", err), os.Remove(staged.Name()))
	}
	return nil
}

// loadConfigCache reads game config from configDir/config_cache.json.
// Returns nil if the file doesn't exist, is unreadable, or is corrupt.
func loadConfigCache(configDir, source string) map[string]GameConfig {
	if configDir == "" || source == "" {
		return nil
	}
	path := filepath.Join(configDir, configCacheFile)
	data, err := os.ReadFile(path) //#nosec G304 -- path is built from os.UserConfigDir + constant filename
	if err != nil {
		return nil
	}
	var cached enrollment
	if unmarshalErr := json.Unmarshal(data, &cached); unmarshalErr != nil || cached.SourceUUID != source {
		return nil
	}
	return cached.Games
}
