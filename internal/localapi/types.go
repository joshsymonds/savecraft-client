package localapi

import (
	"strings"
	"time"
)

// State represents the daemon's lifecycle phase.
type State string

// Daemon lifecycle states.
const (
	StateStarting    State = "starting"
	StateRegistering State = "registering"
	StateRegistered  State = "registered"
	StateRunning     State = "running"
	StateError       State = "error"
)

// BootResponse is the JSON body returned by GET /boot.
type BootResponse struct {
	Version    string `json:"version"`
	Generation string `json:"registrationId,omitempty"`
	// Linked requires positive server confirmation. Running alone only means ready.
	Linked         bool   `json:"linked"`
	DeliveryStatus string `json:"deliveryStatus,omitempty"`
	State          State  `json:"state"`
	Error          string `json:"error,omitempty"`
	PendingVersion string `json:"pendingVersion,omitempty"`
	UpdateFailure  string `json:"updateFailure,omitempty"`
}

// LinkResponse is the JSON body returned by GET /link.
type LinkResponse struct {
	LinkCode  string `json:"linkCode,omitempty"`
	LinkURL   string `json:"linkUrl,omitempty"`
	ExpiresAt string `json:"expiresAt,omitempty"`
	Error     string `json:"error,omitempty"`
	State     State  `json:"state,omitempty"`
}

// ValidAt reports whether the entire pairing link is present and unexpired.
func (r LinkResponse) ValidAt(now time.Time) bool {
	expiry, err := time.Parse(time.RFC3339, r.ExpiresAt)
	return err == nil && now.Before(expiry) && r.LinkCode != "" && r.LinkURL != ""
}

// LogsResponse is the JSON body returned by GET /logs.
type LogsResponse struct {
	Entries []LogEntry `json:"entries"`
}

// OKResponse is the JSON body returned by POST /shutdown and POST /restart.
type OKResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// UpdatePluginsResponse is the JSON body returned by POST /update-plugins.
type UpdatePluginsResponse struct {
	Updated []string `json:"updated"`
	Failed  []string `json:"failed,omitempty"`
	Error   string   `json:"error,omitempty"`
}

// BuildLinkURL constructs the frontend link URL from the base URL and code.
func BuildLinkURL(frontendURL, linkCode string) string {
	return strings.TrimRight(frontendURL, "/") + "/link/" + linkCode
}
