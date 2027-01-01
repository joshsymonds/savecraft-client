package pluginmgr

import (
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/version"
)

// Releases contains only active releases backed by the signed catalog.
// Keep the view fixed-size and sorted at publication, including retags.
// Local overrides remove the old entry even for a valid-looking game ID.
type Releases [32]Activation

// ActiveReleases reads committed catalog metadata without taking the transaction lock.
func (m *Manager) ActiveReleases() Releases {
	m.viewMu.RLock()
	defer m.viewMu.RUnlock()
	return m.releases
}

func (r *Releases) publish(id string, info *PluginInfo) {
	if !publicID(id) {
		return
	}
	for i, row := range r {
		if row.GameID != "" && row.GameID < id {
			continue
		}
		if info == nil || (info.proof == nil && !info.restored) || !version.Public(info.Version) {
			if row.GameID == id {
				copy(r[i:], r[i+1:])
				r[len(r)-1] = Activation{}
			}
			return
		}
		if row.GameID != id {
			copy(r[i+1:], r[i:])
		}
		r[i] = Activation{GameID: strings.Clone(id), Version: strings.Clone(info.Version)}
		return
	}
}

func publicID(id string) bool {
	if id == "" || len(id) > 32 {
		return false
	}
	for i, c := range id {
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || i > 0 && c == '-' {
			continue
		}
		return false
	}
	return true
}
