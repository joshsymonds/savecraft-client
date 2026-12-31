//go:build windows

package main

import (
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

const daemonBinaryName = "savecraftd.exe"

// buildStartDaemonFunc returns a function that spawns the daemon as a detached
// process. The daemon binary is located relative to the tray binary (same directory).
func buildStartDaemonFunc(logger *slog.Logger) func() error {
	return func() error {
		running, err := svcmgr.DaemonRunning(appName)
		if err != nil {
			return fmt.Errorf("check daemon instance: %w", err)
		}
		if running {
			return errDaemonRunning
		}

		trayPath, err := os.Executable()
		if err != nil {
			return fmt.Errorf("resolve tray path: %w", err)
		}

		daemonPath := filepath.Join(filepath.Dir(trayPath), daemonBinaryName)
		if _, statErr := os.Stat(daemonPath); statErr != nil {
			return fmt.Errorf("daemon binary not found: %w", statErr)
		}

		logger.Info("supervisor: spawning daemon", slog.String("path", daemonPath))

		cmd := exec.Command(daemonPath, "run")
		cmd.Env, err = envfile.ChildEnvironment(envfile.EnvFilePath(appName))
		if err != nil {
			return fmt.Errorf("prepare daemon environment: %w", err)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP,
		}

		if startErr := cmd.Start(); startErr != nil {
			return fmt.Errorf("start daemon: %w", startErr)
		}

		_ = cmd.Process.Release()

		return nil
	}
}
