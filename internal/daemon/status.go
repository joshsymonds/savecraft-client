package daemon

import (
	"os"
	"time"
)

// GameStatusInfo describes the live state of a configured game.
type GameStatusInfo struct {
	SavePath       string   `json:"savePath"`
	Enabled        bool     `json:"enabled"`
	Watching       bool     `json:"watching"`
	WatchError     string   `json:"watchError,omitempty"`
	FilesMonitored int      `json:"filesMonitored"`
	FileExtensions []string `json:"fileExtensions"`
	// SaveCount is the number of directories currently watched for this
	// game (d.watchedDirs entries for this gameID). For a
	// directory-unit game each entry is one save directory, so this is the
	// live save count; for a file-unit game it is the number of watched
	// save directories, not individual save files.
	SaveCount int `json:"saveCount"`
}

// DaemonStatus is a snapshot of the daemon's live state, suitable for
// JSON serialization by the diagnostic HTTP endpoint.
type DaemonStatus struct {
	PID           int                       `json:"pid"`
	UpdateFailure string                    `json:"updateFailure,omitempty"`
	Uptime        string                    `json:"uptime"`
	Version       string                    `json:"version"`
	SourceID      string                    `json:"sourceId"`
	WSConnected   bool                      `json:"wsConnected"`
	Games         map[string]GameStatusInfo `json:"games"`
	Delivery      DeliveryStatus            `json:"delivery"`
}

// Status returns a snapshot of the daemon's current state.
// Safe to call from any goroutine (uses RLock).
func (d *Daemon) Status() DaemonStatus {
	connected := d.connected()
	d.mu.RLock()
	defer d.mu.RUnlock()

	saveCounts := make(map[string]int, len(d.cfg.Games))
	for _, owners := range d.watchedDirs {
		for gameID := range owners {
			saveCounts[gameID]++
		}
	}

	games := make(map[string]GameStatusInfo, len(d.cfg.Games))
	for gameID, cfg := range d.cfg.Games {
		games[gameID] = GameStatusInfo{
			SavePath:       cfg.SavePath,
			Enabled:        cfg.Enabled,
			Watching:       saveCounts[gameID] > 0,
			WatchError:     d.monitoring[gameID].problem,
			FilesMonitored: d.monitoring[gameID].monitored,
			FileExtensions: cfg.FileExtensions,
			SaveCount:      saveCounts[gameID],
		}
	}

	return DaemonStatus{
		PID:           os.Getpid(),
		UpdateFailure: d.updateFailure,
		Uptime:        time.Since(d.startTime).Truncate(time.Second).String(),
		Version:       d.cfg.Version,
		SourceID:      d.cfg.SourceID,
		WSConnected:   connected,
		Games:         games,
		Delivery:      d.deliveryStatus(),
	}
}

// DeliveryStatus counts outstanding work. Parsing and socket writes
// never count as cloud confirmation.
type DeliveryStatus struct {
	ConfigPending bool   `json:"configPending,omitempty"`
	Pending       int    `json:"pending"`
	Retrying      int    `json:"retrying"`
	Failed        int    `json:"failed"`
	Problem       string `json:"problem,omitempty"`
}

const deliveryConnected = "Connected"

// DeliveryTitle reports aggregate progress without sending save names or
// paths to the tray. Pairing state remains independent.
func (d *Daemon) DeliveryTitle() string {
	status := d.Status()
	switch {
	case status.Delivery.Failed > 0:
		return "Upload failed — " + status.Delivery.Problem
	case !status.WSConnected:
		return "Offline — waiting to reconnect"
	case status.Delivery.ConfigPending:
		return "Waiting for game configuration"
	case status.Delivery.Retrying > 0:
		return "Retrying uploads"
	case status.Delivery.Pending > 0:
		return "Uploads pending"
	default:
		return deliveryConnected
	}
}
