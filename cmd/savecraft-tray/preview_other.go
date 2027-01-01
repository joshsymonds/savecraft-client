//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Zenity reads the complete plain-text preview from stdin. With no dialog
// provider (e.g. a headless install), fail closed and leave the CLI available.
func previewDiagnostics(ctx context.Context, text string) (bool, error) {
	cmd := exec.CommandContext(
		ctx,
		"zenity",
		"--text-info",
		"--title=Review sanitized Savecraft diagnostics",
		"--width=780",
		"--height=560",
		"--ok-label=Copy to clipboard",
		"--cancel-label=Cancel",
	)
	cmd.Stdin = strings.NewReader(text)
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
			return false, nil
		}
		return false, fmt.Errorf("preview dialog: %w", err)
	}
	return true, nil
}
