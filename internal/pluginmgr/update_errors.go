package pluginmgr

import (
	"slices"
	"strings"
)

// UpdateError preserves individual causes for diagnostics while keeping
// paths and registry URLs out of the message sent to clients.
type UpdateError struct {
	games  []string
	causes []error
}

func (e *UpdateError) add(gameID string, err error) {
	if gameID != "" {
		e.games = append(e.games, gameID)
	}
	e.causes = append(e.causes, err)
}

func (e *UpdateError) result() error {
	if len(e.causes) == 0 {
		return nil
	}
	slices.Sort(e.games)
	return e
}

func (e *UpdateError) Error() string {
	if len(e.games) == 0 {
		return "plugin update check failed"
	}
	return "plugin update failed for " + strings.Join(e.games, ", ")
}

func (e *UpdateError) Unwrap() []error { return e.causes }

// FailedGames returns only the game IDs for display. A registry or local
// directory failure can also prevent the check itself from completing.
func (e *UpdateError) FailedGames() []string { return slices.Clone(e.games) }
