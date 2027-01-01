package pluginmgr

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
)

type enrollmentKey struct{}

// Enrollment ties retry demand to the current daemon configuration. An
// unchanged parser can satisfy a failed readiness check without an activation.
type Enrollment struct {
	Enabled func(string) bool
	Ready   func(string)
}

// WithEnrollment scopes a check to the daemon's live retry requests. Installed
// plugins still receive updates regardless of enrollment.
func WithEnrollment(ctx context.Context, enrollment Enrollment) context.Context {
	return context.WithValue(ctx, enrollmentKey{}, enrollment)
}

// CheckForUpdates returns every successful activation, even if another
// game fails. The caller must process successes before handling the error.
func (m *Manager) CheckForUpdates(ctx context.Context) ([]Activation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var failures UpdateError
	var updated []Activation
	if m.localDir != "" {
		updated = m.checkLocalPlugins(ctx, &failures)
	}
	if m.registry != nil {
		updated = append(updated, m.checkRegistryPlugins(ctx, &failures)...)
	}
	if err := failures.result(); err != nil {
		m.logger.ErrorContext(ctx, "plugin update check failed", slog.Any("games", failures.games))
		return updated, err
	}
	return updated, nil
}

func (m *Manager) checkRegistryPlugins(ctx context.Context, failures *UpdateError) []Activation {
	if err := m.refreshManifest(ctx); err != nil {
		failures.add("", err)
		return nil
	}
	var updated []Activation
	enrollment, scoped := ctx.Value(enrollmentKey{}).(Enrollment)
	for id := range m.pending {
		if scoped && enrollment.Enabled != nil && !enrollment.Enabled(id) {
			delete(m.pending, id)
			continue
		}
		if _, available := m.manifest[id]; !available && m.localOverride(id) == "" {
			failures.add(id, fmt.Errorf("requested plugin %s unavailable", id))
		}
	}
	for id, info := range m.manifest {
		if err := validateGameID(id); err != nil {
			failures.add("", err)
			continue
		}
		if m.localOverride(id) != "" {
			continue
		}
		changed, err := m.updateInstalled(ctx, id, info)
		if err != nil {
			failures.add(id, err)
			continue
		}
		if changed {
			updated = append(updated, Activation{GameID: id, Version: info.Version})
		} else if _, loaded := m.active[id]; loaded && enrollment.Ready != nil {
			enrollment.Ready(id)
		}
	}
	return updated
}

// A failed load of a current cache entry must be retried. A game that
// has never been requested should not be downloaded by the periodic check.
func (m *Manager) updateInstalled(ctx context.Context, id string, info PluginInfo) (bool, error) {
	if m.acceptActive(ctx, id, info) {
		return false, nil
	}
	if _, loaded := m.active[id]; !loaded && !m.pending[id] {
		version, err := m.cache.version(id)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if version == info.Version {
			return false, nil
		}
	}
	cached, err := m.cache.read(id)
	if damage, ok := errors.AsType[*corruptPayloadError](err); ok {
		return m.repairPayload(ctx, id, info, damage)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return m.applyUpdate(ctx, id, info, cached)
}

// Both notifications and periodic checks can retry a cached but inactive parser.
func (m *Manager) applyUpdate(ctx context.Context, id string, info PluginInfo, cached generation) (bool, error) {
	if cached.Version != info.Version {
		return m.install(ctx, id, info, cached)
	}
	if err := m.verifyPlugin(id, cached.wasm, cached.Signature, info.SHA256); err != nil {
		return m.install(ctx, id, info, generation{})
	}
	active, loaded := m.active[id]
	if err := m.activateCached(ctx, id, info, cached); err != nil {
		return false, err
	}
	return !loaded || !sameParser(active, info), nil
}

func (m *Manager) checkLocalPlugins(ctx context.Context, failures *UpdateError) []Activation {
	entries, err := os.ReadDir(m.localDir)
	if err != nil {
		failures.add("", err)
		return nil
	}
	var updated []Activation
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id := entry.Name()
		path := filepath.Join(m.localDir, id, "parser.wasm")
		wasm, readErr := os.ReadFile(filepath.Clean(path))
		if errors.Is(readErr, fs.ErrNotExist) {
			continue
		}
		if readErr != nil {
			failures.add(id, readErr)
			continue
		}
		previous := m.localHashes[id]
		if loadErr := m.loadFromLocal(ctx, id, path, wasm); loadErr != nil {
			failures.add(id, loadErr)
			continue
		}
		if previous != m.localHashes[id] {
			updated = append(updated, Activation{GameID: id})
		} else if enrollment, ok := ctx.Value(enrollmentKey{}).(Enrollment); ok && enrollment.Ready != nil {
			enrollment.Ready(id)
		}
	}
	return updated
}
