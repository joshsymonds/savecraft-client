package daemon

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

// StatusHandler returns an HTTP handler that serves the daemon's live
// diagnostic state as JSON. Intended for localhost-only access.
func StatusHandler(d *Daemon) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Preserve watch state without publishing the source, game IDs, paths
		// or custom file patterns. Ordinals are local to the current configuration.
		status := d.Status()
		status.SourceID = ""
		status.Version = localapi.DiagnosticVersion(status.Version)
		games := make(map[string]GameStatusInfo, len(status.Games))
		for i, id := range slices.Sorted(maps.Keys(status.Games)) {
			game := status.Games[id]
			games[strconv.Itoa(i+1)] = GameStatusInfo{
				Enabled:    game.Enabled,
				Watching:   game.Watching,
				SaveCount:  game.SaveCount,
				WatchError: game.WatchError, FilesMonitored: game.FilesMonitored,
			}
		}
		status.Games = games
		if err := json.NewEncoder(w).Encode(status); err != nil {
			http.Error(w, "status unavailable", http.StatusInternalServerError)
		}
	})
}
