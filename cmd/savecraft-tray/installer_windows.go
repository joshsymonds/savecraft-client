package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

// Only the installed tray polling the same daemon can acknowledge setup.
// The installer creates the event on demand. Nothing survives the attempt.
func pollEvent(exe, port string, b bootStatus) *uint16 {
	key := strings.Join([]string{strings.ToLower(filepath.Clean(exe)), port, b.Version, b.Generation}, "\x00")
	return trayObject(fmt.Sprintf("Ready_%x", sha256.Sum256([]byte(key))))
}

func trayReporter(port string, replacement bool) func(bootStatus) {
	exe, err := os.Executable()
	if err != nil {
		return nil
	}
	return trayReporterFor(exe, port, replacement)
}

func trayReporterFor(exe, port string, replacement bool) func(bootStatus) {
	exe = publishedTrayPath(exe, replacement)
	return func(b bootStatus) {
		event, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, pollEvent(exe, port, b))
		if err == nil {
			_ = windows.SetEvent(event)
			windows.CloseHandle(event)
		}
	}
}

func trayReady(exe, port string, b bootStatus) bool {
	event, err := windows.CreateEvent(nil, 0, 0, pollEvent(exe, port, b))
	if event != 0 {
		defer windows.CloseHandle(event)
	}
	if err != nil {
		return false
	}
	result, err := windows.WaitForSingleObject(event, uint32((2*pollInterval)/time.Millisecond))
	return err == nil && result == windows.WAIT_OBJECT_0
}

// The scheduled process runs outside the installer's job. A per-attempt
// event prevents a late launch from running setup after the waiter exits.
func bootstrap(exe, id string) error {
	launched, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, windows.StringToUTF16Ptr(id))
	if err != nil {
		return fmt.Errorf("open setup launch event: %w", err)
	}
	defer windows.CloseHandle(launched)
	success, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, windows.StringToUTF16Ptr(id+"_ok"))
	if err != nil {
		return fmt.Errorf("open setup success event: %w", err)
	}
	defer windows.CloseHandle(success)
	failure, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, windows.StringToUTF16Ptr(id+"_error"))
	if err != nil {
		return fmt.Errorf("open setup failure event: %w", err)
	}
	defer windows.CloseHandle(failure)
	ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(filepath.Dir(exe), daemonBinaryName), "setup")
	if err := startSetup(cmd, id); err != nil {
		return err
	}
	if signalErr := windows.SetEvent(launched); signalErr != nil {
		return fmt.Errorf("signal setup launch: %w", signalErr)
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		_ = windows.SetEvent(failure)
		return fmt.Errorf("wait for setup: %w", waitErr)
	}
	if signalErr := windows.SetEvent(success); signalErr != nil {
		return fmt.Errorf("signal setup completion: %w", signalErr)
	}
	return nil
}

// A delayed first request and its retry may both reach bootstrap. Only a
// failed Start can return the permit, before setup could change credentials.
func startSetup(cmd *exec.Cmd, id string) error {
	permit, err := windows.OpenEvent(windows.SYNCHRONIZE|windows.EVENT_MODIFY_STATE, false,
		windows.StringToUTF16Ptr(id+"_permit"))
	if err != nil {
		return fmt.Errorf("open setup permit: %w", err)
	}
	defer windows.CloseHandle(permit)
	if result, waitErr := windows.WaitForSingleObject(permit, 0); waitErr != nil || result != windows.WAIT_OBJECT_0 {
		return errors.New("setup permit unavailable")
	}
	if err := cmd.Start(); err != nil {
		_ = windows.SetEvent(permit)
		return fmt.Errorf("start setup: %w", err)
	}
	return nil
}

// A one-shot trigger already in the past runs only on demand. Give it an
// end boundary so Task Scheduler can reclaim the record even if MSI or
// the machine stops before the ordinary delete. Never update an existing task.
const createLaunchTask = `
$ErrorActionPreference = 'Stop'
$scheduler = New-Object -ComObject Schedule.Service
$scheduler.Connect()
$definition = $scheduler.NewTask(0)
$definition.Settings.DisallowStartIfOnBatteries = $false
$definition.Settings.StopIfGoingOnBatteries = $false
$definition.Settings.DeleteExpiredTaskAfter = 'PT1M'
$trigger = $definition.Triggers.Create(1)
$now = [DateTime]::Now
$trigger.StartBoundary = $now.AddDays(-1).ToString('s')
$trigger.EndBoundary = $now.AddMinutes(5).ToString('s')
$action = $definition.Actions.Create(0)
$action.Path = $env:SAVECRAFT_TRAY_IMAGE
$action.Arguments = '--bootstrap ' + $env:SAVECRAFT_LAUNCH
$sid = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
[void]$scheduler.GetFolder('\').RegisterTaskDefinition($env:SAVECRAFT_LAUNCH,$definition,2,$sid,$null,3)
`

func schedule(exe string, log *os.File) error {
	if err := checkLegacyTray(); err != nil {
		return startupError("Exit the earlier Savecraft tray or sign out of previous sessions, then restart Savecraft.")
	}
	// MSI product versions may differ from the embedded daemon version.
	versionCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	output, err := exec.CommandContext(versionCtx, filepath.Join(filepath.Dir(exe), daemonBinaryName), "version").
		Output()
	if err != nil {
		return startupError("Could not read installed daemon version")
	}
	version, ok := strings.CutPrefix(strings.TrimSpace(string(output)), "savecraft-daemon ")
	if !ok || version == "" {
		return startupError("missing installed daemon version")
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return startupError("Could not locate Task Scheduler")
	}
	task := "Savecraft_Launch_" + rand.Text()
	permit, err := windows.CreateEvent(nil, 0, 1, windows.StringToUTF16Ptr(task+"_permit"))
	if err != nil {
		return startupError("Could not create setup permit")
	}
	defer windows.CloseHandle(permit)
	event, err := windows.CreateEvent(nil, 1, 0, windows.StringToUTF16Ptr(task))
	if err != nil {
		return startupError("Could not create launch event")
	}
	defer windows.CloseHandle(event)
	success, err := windows.CreateEvent(nil, 1, 0, windows.StringToUTF16Ptr(task+"_ok"))
	if err != nil {
		return startupError("Could not create success event")
	}
	defer windows.CloseHandle(success)
	failure, err := windows.CreateEvent(nil, 1, 0, windows.StringToUTF16Ptr(task+"_error"))
	if err != nil {
		return startupError("Could not create failure event")
	}
	defer windows.CloseHandle(failure)
	run := func(args ...string) error {
		// Revoke any unclaimed permit before waiting on scheduler cleanup.
		if args[0] == "/delete" {
			_ = windows.ResetEvent(permit)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		if args[0] == "/create" {
			shell := filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe")
			cmd = exec.CommandContext(ctx, shell, "-NoProfile", "-NonInteractive", "-Command", createLaunchTask)
			cmd.Env = append(os.Environ(), "SAVECRAFT_TRAY_IMAGE="+exe, "SAVECRAFT_LAUNCH="+task)
		} else {
			cmd = exec.CommandContext(ctx, filepath.Join(sys, "schtasks.exe"), args...)
		}
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
		// Leave both streams disconnected. Scheduler output can include profile paths.
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("run scheduler: %w", err)
		}
		return nil
	}
	waitLaunch := func() error {
		result, waitErr := windows.WaitForSingleObject(event, 15000)
		if waitErr != nil {
			return fmt.Errorf("wait for setup launch: %w", waitErr)
		}
		if result != windows.WAIT_OBJECT_0 {
			return fmt.Errorf("unexpected launch wait result %d", result)
		}
		return nil
	}
	waitSetup := func() error {
		result, waitErr := windows.WaitForMultipleObjects([]windows.Handle{success, failure}, false, 75000)
		if waitErr != nil || result != windows.WAIT_OBJECT_0 {
			return errors.New("setup did not complete successfully")
		}
		return nil
	}
	healthy := func() bool { return startupHealthy(log, exe, version) }
	return launchTask(log, task, run, waitLaunch, waitSetup, healthy)
}

func startupHealthy(log *os.File, exe, version string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	client, port, err := trayClient()
	if err != nil {
		fmt.Fprintln(log, "Check the Savecraft profile and status port, then restart the tray.")
		return false
	}
	var samples startupSamples
	for ctx.Err() == nil {
		b, err := readBoot(ctx, client)
		ready := err == nil && b.ready() && b.Version == version && trayReady(exe, port, b)
		if samples.observe(b, version, ready) {
			// Check for a late predecessor once, after the installed tray has settled.
			if checkLegacyTray() == nil {
				return true
			}
			samples = startupSamples{}
		}
		time.Sleep(time.Second)
	}
	return false
}

const startupRecovery = "Check Task Scheduler and internet access, then run savecraftd.exe setup " +
	"in the installation directory. See the newest startup*.log there."

func runInstaller() bool {
	if len(os.Args) < 2 {
		return false
	}
	exe, err := os.Executable()
	switch os.Args[1] {
	case "--check-upgrade":
		if len(os.Args) < 3 {
			os.Exit(1)
		}
		base, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
		if err == nil {
			err = guardInstalled(filepath.Join(base, "Savecraft"), func() (string, error) {
				return svcmgr.GuardMSI(appName, os.Args[3:])
			})
		}
		if errors.Is(err, errShutdown) {
			installerError("Savecraft maintenance blocked",
				"Could not confirm that Savecraft stopped safely. Exit Savecraft or sign out of previous "+
					"Windows sessions, then retry under the original Windows login.")
		}
		if err != nil {
			installerError(
				"Savecraft upgrade blocked",
				"Upgrade stopped. The previous installer may close unrelated programs. Do not uninstall. "+
					"Run the latest signed Savecraft installer under the original Windows login.",
			)
		}
		return true
	case "--bootstrap":
		if len(os.Args) != 3 || err != nil || bootstrap(exe, os.Args[2]) != nil {
			os.Exit(1)
		}
		return true
	case "--install":
		if len(os.Args) != 4 {
			os.Exit(1)
		}
		err = installWithLog(os.Args[3])
		if err != nil {
			installerError(
				"Savecraft startup failed",
				startupMessage(err)+"\n"+startupRecovery,
			)
		}
		return true
	}
	return false
}

func installerError(title, msg string) {
	if len(os.Args) >= 3 && (os.Args[2] == "5" || os.Args[2] == "4") {
		windows.MessageBox(0, windows.StringToUTF16Ptr(msg), windows.StringToUTF16Ptr(title), windows.MB_ICONERROR)
	}
	os.Exit(1)
}

func installWithLog(exe string) error {
	log, err := createStartupLog(filepath.Dir(exe))
	if err != nil {
		return err
	}
	defer log.Close()
	if err := schedule(exe, log); err != nil {
		fmt.Fprintln(log, startupMessage(err), startupRecovery)
		return err
	}
	return nil
}
