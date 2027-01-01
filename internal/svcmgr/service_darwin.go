//go:build darwin

package svcmgr

import (
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// PlistContent returns the launchd plist XML for the daemon agent.
func PlistContent(cfg Config, exePath string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}

	logDir := filepath.Join(home, "Library", "Logs", cfg.AppName)

	var buf strings.Builder

	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString(
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n",
	)
	buf.WriteString(`<plist version="1.0">` + "\n")
	buf.WriteString("<dict>\n")

	buf.WriteString("    <key>Label</key>\n")
	buf.WriteString("    <string>" + html.EscapeString(cfg.Name) + "</string>\n")

	buf.WriteString("    <key>ProgramArguments</key>\n")
	buf.WriteString("    <array>\n")
	buf.WriteString("        <string>" + html.EscapeString(exePath) + "</string>\n")
	buf.WriteString("        <string>run</string>\n")
	buf.WriteString("    </array>\n")

	buf.WriteString("    <key>KeepAlive</key>\n")
	buf.WriteString("    <true/>\n")

	buf.WriteString("    <key>RunAtLoad</key>\n")
	buf.WriteString("    <true/>\n")

	buf.WriteString("    <key>StandardOutPath</key>\n")
	buf.WriteString("    <string>" + html.EscapeString(filepath.Join(logDir, "stdout.log")) + "</string>\n")

	buf.WriteString("    <key>StandardErrorPath</key>\n")
	buf.WriteString("    <string>" + html.EscapeString(filepath.Join(logDir, "stderr.log")) + "</string>\n")

	buf.WriteString("</dict>\n")
	buf.WriteString("</plist>\n")

	return buf.String()
}

func plistPath(cfg Config) string {
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}

	return filepath.Join(home, "Library", "LaunchAgents", cfg.Name+".plist")
}

func install(cfg Config, exePath string, run commandRunner) error {
	plist := plistPath(cfg)

	if mkErr := os.MkdirAll(filepath.Dir(plist), 0o750); mkErr != nil {
		return fmt.Errorf("create LaunchAgents directory: %w", mkErr)
	}

	content := PlistContent(cfg, exePath)
	if writeErr := os.WriteFile(plist, []byte(content), 0o600); writeErr != nil {
		return fmt.Errorf("write launchd plist: %w", writeErr)
	}

	return launchctlRun(run, "load", "-w", plist)
}

func removeService(cfg Config, system removalSystem, _ *removalPlan, finish func() error) error {
	plist, err := inspectFile(plistPath(cfg))
	if err != nil {
		return err
	}
	if plist.info != nil {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		matches, err := plist.equals(PlistContent(cfg, exe))
		if err != nil {
			return err
		}
		if !matches {
			return errors.New("unrecognized launch agent")
		}
		if err := launchctlRun(system.run, "unload", plist.path); err != nil {
			return err
		}
	}
	return withProfileLock(cfg.AppName, unix.LOCK_EX, func() error {
		if err := confirmProcessesStopped(cfg, system); err != nil {
			return err
		}
		if plist.info != nil {
			if err := plist.remove(); err != nil {
				return err
			}
		}
		return finish()
	})
}

// Older manual daemons have no instance guard or launch agent.
func confirmProcessesStopped(cfg Config, system removalSystem) error {
	run := system.run
	out, err := run("/bin/ps", "-U", strconv.Itoa(os.Getuid()), "-o", "pid=,comm=")
	if err != nil {
		return fmt.Errorf("cannot check daemon shutdown: %w", err)
	}
	selfSeen := false
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		pid, image, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			return errors.New("cannot identify running user process")
		}
		if pid == strconv.Itoa(os.Getpid()) {
			selfSeen = true
			continue
		}
		name := filepath.Base(strings.TrimSpace(image))
		if daemonImage(name, cfg) {
			return errors.New("daemon shutdown not confirmed")
		}
	}
	if !selfSeen {
		return errors.New("incomplete user process list")
	}
	return nil
}

func checkMount(_, _ *os.Root) error { return nil }

func openTarget(dir *os.Root, name string) (*os.File, error) {
	return dir.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
}

func renameExclusive(from int, old string, to int, newName string) error {
	return unix.RenameatxNp(from, old, to, newName, unix.RENAME_EXCL)
}

func serviceStart(cfg Config, run commandRunner) error {
	return launchctlRun(run, "start", cfg.Name)
}

func serviceStop(cfg Config, run commandRunner) error {
	return launchctlRun(run, "stop", cfg.Name)
}

func serviceRestart(cfg Config, run commandRunner) error {
	if err := serviceStop(cfg, run); err != nil {
		return err
	}

	return serviceStart(cfg, run)
}

func launchctlRun(run commandRunner, args ...string) error {
	out, err := run("launchctl", args...)
	if err != nil {
		return fmt.Errorf("launchctl %s: %s: %w", strings.Join(args, " "), strings.TrimSpace(string(out)), err)
	}

	return nil
}

func lockInstance(dir *os.File, _ string, mode int) error {
	if err := unix.Flock(int(dir.Fd()), mode|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock profile: %w", err)
	}
	return nil
}
