package cmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
)

// buildDiagnosticsCommand provides a local preview on headless installations.
func buildDiagnosticsCommand(appName, statusPort string) *cobra.Command {
	return &cobra.Command{
		Use:   "diagnostics",
		Short: "Preview sanitized diagnostics locally",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := profileClient(appName, statusPort)
			if err != nil {
				return &commandError{"Check the Savecraft profile and SAVECRAFT_STATUS_PORT.", err}
			}
			entries, err := client.Logs(cmd.Context())
			if err != nil {
				return &commandError{"Diagnostics unavailable. Check the daemon and local port.", err}
			}
			if _, err := fmt.Fprint(cmd.OutOrStdout(), localapi.FormatDiagnostics(entries)); err != nil {
				return &commandError{"Could not write diagnostics. Check output permissions.", err}
			}
			return nil
		},
	}
}
