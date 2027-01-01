// Package cmd implements the cobra CLI for the savecraft daemon.
package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

const (
	registrationAdvice = "Source registration failed. Check your connection and server settings."
	persistAdvice      = "Could not save credentials. Check config folder permissions and disk space."
	serviceDisplayName = "Savecraft Daemon"
	serviceDescription = "Syncs game saves to the cloud via Savecraft"
	envAuthToken       = "SAVECRAFT_AUTH_TOKEN"
	envServerURL       = "SAVECRAFT_SERVER_URL"
)

// Execute builds the command tree and runs the root command.
// When invoked with no subcommand, the daemon runs (same as "run").
// All string params are compile-time defaults (set via ldflags in main).
func Execute(version, serverURL, installURL, appName, statusPort, frontendURL string) error {
	// Cover standard-library logging during setup and other commands, before
	// the long-running daemon installs its versioned ring buffer.
	slog.SetDefault(slog.New(localapi.NewDiagnosticHandler(slog.NewJSONHandler(os.Stderr, nil), version)))
	runFn := buildRunFunc(version, serverURL, installURL, appName, statusPort, frontendURL)

	root := &cobra.Command{
		Use:           "savecraftd",
		Short:         "Savecraft daemon — syncs game saves to the cloud",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          runFn,
	}

	runCmd := &cobra.Command{
		Use:   "run",
		Short: "Run the daemon (default when no subcommand is given)",
		RunE:  runFn,
	}

	svcCfg := svcmgr.Config{
		Name:        appName + "-daemon",
		DisplayName: serviceDisplayName,
		Description: serviceDescription,
		AppName:     appName,
	}

	root.AddCommand(runCmd)
	root.AddCommand(buildServiceCommand("install", "Install the daemon as an OS service", svcCfg))
	root.AddCommand(buildUninstallCommand(svcCfg))
	root.AddCommand(buildServiceCommand("start", "Start the daemon OS service", svcCfg))
	root.AddCommand(buildStopCommand(svcCfg, statusPort))
	root.AddCommand(buildRepairCommand(appName, statusPort))
	root.AddCommand(buildUpdatePluginsCommand(appName, statusPort))
	root.AddCommand(buildSetupCommand(serverURL, appName, statusPort, version))
	root.AddCommand(buildVerifyCommand(appName, serverURL))
	root.AddCommand(buildVersionCommand(version))
	root.AddCommand(buildDiagnosticsCommand(appName, statusPort))

	return executeCommand(root, version)
}

// commandError keeps a fixed, player-facing explanation separate from
// the underlying error. Never format the cause for command output.
type commandError struct {
	advice string
	cause  error
}

func (e *commandError) Error() string { return e.advice }
func (e *commandError) Unwrap() error { return e.cause }

func executeCommand(root *cobra.Command, version string) error {
	// Cobra's default error includes arbitrary arguments, URLs and nested errors.
	// Display only locally defined advice, the registered name and the build.
	if command, err := root.ExecuteC(); err != nil {
		name := "daemon"
		if command != nil {
			name = command.Name()
		}
		advice := "Check the command arguments, daemon settings and service status."
		if failure, ok := errors.AsType[*commandError](err); ok {
			advice = failure.advice
		}
		fmt.Fprintf(
			root.ErrOrStderr(),
			"Savecraft %s (%s) failed. %s\n",
			name,
			localapi.DiagnosticVersion(version),
			advice,
		)
		return &commandError{advice, err}
	}

	return nil
}

// buildServiceCommand creates a cobra command that invokes svcmgr.Control
// for the given action (install, uninstall, start).
func buildServiceCommand(action, short string, cfg svcmgr.Config) *cobra.Command {
	return &cobra.Command{
		Use:   action,
		Short: short,
		RunE: func(_ *cobra.Command, _ []string) error {
			if err := svcmgr.Control(cfg, action); err != nil {
				return fmt.Errorf("service %s: %w", action, err)
			}

			fmt.Printf("Service %s: success\n", action)

			return nil
		},
	}
}

func profileClient(appName, statusPort string) (*localapi.Client, error) {
	port, err := envfile.StatusPort(appName, statusPort)
	if err != nil {
		return nil, fmt.Errorf("read status port: %w", err)
	}
	client, err := localapi.NewProfileClient("http://localhost:"+port, appName)
	if err != nil {
		return nil, fmt.Errorf("identify profile: %w", err)
	}
	return client, nil
}

// buildRepairCommand creates a cobra command that triggers re-pairing via the
// local API /repair endpoint.
func buildRepairCommand(appName, statusPort string) *cobra.Command {
	return &cobra.Command{
		Use:   "repair",
		Short: "Re-pair the daemon with a different user account",
		RunE: func(_ *cobra.Command, _ []string) error {
			client, err := profileClient(appName, statusPort)
			if err != nil {
				return err
			}

			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()

			resp, err := client.Repair(ctx)
			if err != nil {
				return fmt.Errorf("repair: %w", err)
			}

			fmt.Printf("Re-pairing initiated.\n\n  Link this source: %s\n  Code: %s\n\n", resp.LinkURL, resp.LinkCode)

			return nil
		},
	}
}

// buildUpdatePluginsCommand creates a cobra command that triggers an immediate
// plugin update check via the local API /update-plugins endpoint.
func buildUpdatePluginsCommand(appName, statusPort string) *cobra.Command {
	return &cobra.Command{
		Use:   "update-plugins",
		Short: "Check for and download plugin updates",
		RunE: func(cmd *cobra.Command, _ []string) error {
			client, err := profileClient(appName, statusPort)
			if err != nil {
				return err
			}

			ctx, cancel := context.WithTimeout(cmd.Context(), 2*time.Minute)
			defer cancel()

			resp, err := client.UpdatePlugins(ctx)
			if resp != nil && len(resp.Updated) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "Updated: %s\n", strings.Join(resp.Updated, ", "))
			}
			if err != nil {
				advice := "Check the daemon connection and retry the plugin update."
				if resp != nil && len(resp.Failed) > 0 {
					fmt.Fprintf(cmd.OutOrStdout(), "Failed: %s\n", strings.Join(resp.Failed, ", "))
					advice = "Check network and disk access, then retry the plugin update."
				}
				return &commandError{advice, err}
			}

			if len(resp.Updated) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "All plugins are up to date.")
			}

			return nil
		},
	}
}

func buildStopCommand(cfg svcmgr.Config, statusPort string) *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the running daemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			message := "Daemon shutdown requested"
			// A synchronous systemd stop job waits for the service cgroup
			// and suppresses Restart=always across daemon handoffs.
			if runtime.GOOS == osLinux {
				err := svcmgr.Control(cfg, "stop")
				if err == nil {
					fmt.Fprintln(cmd.OutOrStdout(), "Daemon stopped")
					return nil
				}
				if !errors.Is(err, svcmgr.ErrNoUserUnit) {
					return fmt.Errorf("stop service: %w", err)
				}
			}
			client, err := profileClient(cfg.AppName, statusPort)
			if err != nil {
				return err
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			if err := client.Shutdown(ctx); err != nil {
				return fmt.Errorf("stop daemon: %w", err)
			}

			fmt.Fprintln(cmd.OutOrStdout(), message)

			return nil
		},
	}
}
