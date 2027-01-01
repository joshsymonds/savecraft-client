package svcmgr

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	"github.com/joshsymonds/savecraft-client/internal/appname"
)

func (f removalFile) linkedConfig() (bool, error) {
	file, err := f.open()
	if err != nil {
		return false, err
	}
	defer file.Close()
	return multipleLinks(file)
}

func multipleLinks(file *os.File) (bool, error) {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(file.Fd()), &info); err != nil {
		return false, fmt.Errorf("inspect configuration links: %w", err)
	}
	return info.NumberOfLinks != 1, nil
}

func redirected(info os.FileInfo) bool {
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// The installed CLI must exit so MSI can remove its executable.
// Wait for the parent, execute the same uninstall command under a unique
// image name and remove that copy after it exits. Keep only its status log.
// All variable paths travel as data, never as PowerShell source.
const handoff = `
$ErrorActionPreference = 'Stop'
try {
    $parent = Get-Process -Id ([int]$env:SAVECRAFT_PARENT) -ErrorAction SilentlyContinue
    if ($parent -and !$parent.WaitForExit(30000)) { throw 'parent still running' }
    $child = New-Object System.Diagnostics.ProcessStartInfo
    $child.FileName = $env:SAVECRAFT_HELPER
    $child.Arguments = 'uninstall'
    $child.UseShellExecute = $false
    $child.RedirectStandardOutput = $true
    $child.RedirectStandardError = $true
    $p = [System.Diagnostics.Process]::Start($child)
    $stdout = $p.StandardOutput.ReadToEndAsync()
    $stderr = $p.StandardError.ReadToEndAsync()
    if (!$p.WaitForExit(600000)) { $p.Kill(); throw 'removal timeout' }
    [Console]::Write($stdout.Result)
    [Console]::Write($stderr.Result)
    if ($p.ExitCode -ne 0) { throw 'incomplete' }
    $result = 'MSI removal confirmed.'
} catch {
    $result = 'Removal incomplete'
} finally {
    try { [IO.File]::Delete($env:SAVECRAFT_HELPER) } catch { $result = 'Removal incomplete: temporary helper remains' }
    [Console]::WriteLine($result)
}
`

func (product msiProduct) launchHelper(shell, base, exe string, out io.Writer, start func(*exec.Cmd) error) error {
	if err := product.requireScopedRemoval(); err != nil {
		return err
	}
	src, err := os.Open(exe)
	if err != nil {
		return err
	}
	defer src.Close()
	helper, err := os.CreateTemp(base, "Savecraft-remove-*.exe")
	if err != nil {
		return err
	}
	launched := false
	defer func() {
		if !launched {
			_ = os.Remove(helper.Name())
		}
	}()
	_, copyErr := io.Copy(helper, src)
	if err := errors.Join(copyErr, helper.Close()); err != nil {
		return err
	}
	report, err := os.CreateTemp(base, "Savecraft-removal-*.log")
	if err != nil {
		return err
	}
	defer report.Close()
	if _, err := fmt.Fprintln(report, "Removal pending."); err != nil {
		report.Close()
		_ = os.Remove(report.Name())
		return fmt.Errorf("create MSI status log: %w", err)
	}
	cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", handoff)
	cmd.Env = append(
		os.Environ(),
		"SAVECRAFT_HELPER="+helper.Name(),
		"SAVECRAFT_MSI_PRODUCT="+product.code,
		fmt.Sprintf("SAVECRAFT_PARENT=%d", os.Getpid()),
	)
	cmd.Stdout, cmd.Stderr = report, report
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	if err := start(cmd); err != nil {
		report.Close()
		_ = os.Remove(report.Name())
		return fmt.Errorf("start MSI removal helper: %w", err)
	}
	launched = true
	// The report lives in the verified local app-data folder. Its random
	// filename is sufficient to locate it without disclosing the profile.
	location := filepath.Join("%LOCALAPPDATA%", filepath.Base(report.Name()))
	if _, err := fmt.Fprintln(out, "Removal pending. Final status:", location); err != nil {
		// This handoff is already running. Do not advise a second uninstall.
		return &RemovalReportError{location: location, cause: err}
	}
	return ErrRemovalPending
}

type windowsInstall struct {
	dir, daemon, tray string
	exe               string
	helper            bool
	entries           map[string]string
	present           []string
}

func inspectWindowsInstall(base, exe, code string) (windowsInstall, error) {
	install := filepath.Join(base, "Savecraft")
	daemon := filepath.Join(install, "savecraftd.exe")
	tray := filepath.Join(install, "savecraft-tray.exe")
	helper := strings.EqualFold(os.Getenv("SAVECRAFT_HELPER"), exe)
	if helper && (code == "" || code != os.Getenv("SAVECRAFT_MSI_PRODUCT")) {
		return windowsInstall{}, errors.New("MSI registration changed during handoff")
	}
	if code != "" && !helper && !strings.EqualFold(exe, daemon) {
		return windowsInstall{}, errors.New("run uninstall from the installed Savecraft daemon")
	}
	entries := map[string]string{"Savecraft Daemon": `"` + daemon + `" run`, "Savecraft Tray": `"` + tray + `"`}
	present, err := startupEntries(entries)
	if err != nil {
		return windowsInstall{}, err
	}
	return windowsInstall{
		dir:     install,
		daemon:  daemon,
		tray:    tray,
		exe:     exe,
		helper:  helper,
		entries: entries,
		present: present,
	}, nil
}

func uninstallPlatform(cfg Config, paths UninstallPaths, out io.Writer, sys removalSystem, finish finishRemoval) error {
	run := sys.run
	base, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return err
	}
	roaming, err := windows.KnownFolderPath(windows.FOLDERID_RoamingAppData, 0)
	if err != nil {
		return err
	}
	folder := appname.TitleName(cfg.AppName)
	if !strings.EqualFold(paths.DataDir, filepath.Join(base, folder)) ||
		!strings.EqualFold(paths.ConfigDir, filepath.Join(roaming, folder)) {
		return errors.New("cannot verify Windows installation locations")
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	shell := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	registration, err := InspectMSI(system, base, "")
	code := registration.Product
	if err != nil {
		return err
	}
	product := msiProduct{code: code, query: featureState}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	// Production and staging use the same WiX install folder and UpgradeCode.
	// Only the installed CLI can identify which flavor owns the registration.
	install, err := inspectWindowsInstall(base, exe, code)
	if err != nil {
		return err
	}
	if code != "" {
		if registration.Kind != "scoped" {
			return ErrMSIUpgradeRequired
		}
		if _, checkErr := install.checkSetup(cfg.AppName, code, removeAction, "", nil); checkErr != nil {
			return checkErr
		}
	}
	if code != "" && !install.helper {
		return product.launchHelper(shell, base, exe, out, startDetached)
	}
	// Only the process performing removal needs to read and authenticate
	// cached payloads. Finish planning before making any service changes.
	plan, err := planRemoval(paths)
	if err != nil {
		return err
	}
	if code != "" {
		if removeErr := product.removeInstalled(system, base, install, run); removeErr != nil {
			return removeErr
		}
	}
	return product.finishWindows(cfg.AppName, install, out, run, plan, finish)
}

func (product msiProduct) removeInstalled(system, base string, install windowsInstall, run commandRunner) error {
	if msiErr := product.runMSI(filepath.Join(system, "msiexec.exe"), run); msiErr != nil {
		return msiErr
	}
	remaining, err := InspectMSI(system, base, "")
	if err != nil || remaining.Kind != "absent" {
		return errors.New("MSI removal not confirmed")
	}
	for _, path := range []string{install.daemon, install.tray} {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			return errors.New("MSI executable removal not confirmed")
		}
	}

	return nil
}

func (product msiProduct) finishWindows(
	app string,
	install windowsInstall,
	out io.Writer,
	run commandRunner,
	plan *removalPlan,
	finish finishRemoval,
) error {
	entered := false
	err := WithDaemonInstance(app, func() error {
		entered = true
		recheck := func() error { return checkProcesses(install.dir, verifyStopped) }
		if checkErr := recheck(); checkErr != nil {
			return checkErr
		}
		if product.code == "" {
			// Pin the matching unmanaged images through startup removal.
			_, checkErr := install.checkSetup(app, "", removeAction, "", func() error {
				return install.removeStartup(run)
			})
			if checkErr != nil {
				return checkErr
			}
			fmt.Fprintln(out, "No registered MSI. Unmanaged executables preserved.")
		}
		remaining, err := startupEntries(install.entries)
		if err != nil || len(remaining) != 0 {
			return errors.New("startup entry removal not confirmed")
		}
		return finish(plan, recheck)
	})
	if err == nil && !entered {
		return errors.New("daemon shutdown not confirmed")
	}
	return err
}

func (install windowsInstall) removeStartup(run commandRunner) error {
	// Profile inspection may take time. Check both commands again before
	// deleting any value and never delete a newly added entry.
	if _, err := startupEntries(install.entries); err != nil {
		return err
	}
	var failures []error
	for _, name := range install.present {
		if err := uninstall(Config{DisplayName: name}, run); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func startDetached(cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

func (product msiProduct) runMSI(msiexec string, run commandRunner) error {
	// The registration may have changed while the parent exited or the
	// helper verified the profile. Never reuse the parent's feature state.
	if err := product.requireScopedRemoval(); err != nil {
		return err
	}
	_, err := run(msiexec, "/x", product.code, "/qn", "/norestart")
	var exit interface{ ExitCode() int }
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case 1602:
			return errors.New("MSI removal canceled")
		case 1641, 3010:
			return errors.New("MSI removal requires reboot, local cleanup deferred")
		}
	}
	if err != nil {
		return fmt.Errorf("MSI removal failed: %w", err)
	}
	return nil
}

func startupEntries(expected map[string]string) ([]string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer key.Close()
	var present []string
	for name, want := range expected {
		value, _, err := key.GetStringValue(name)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil || !strings.EqualFold(value, want) {
			return nil, errors.New("unrecognized Savecraft startup entry")
		}
		present = append(present, name)
	}
	return present, nil
}

type msiProduct struct {
	code  string
	query func(product, feature string) int32
}

// A snapshot cannot protect a namesake started before a legacy package's
// image-wide CloseApplication action. Only a locally installed marker on
// the verified product authorizes automated removal.
func (product msiProduct) requireScopedRemoval() error {
	const installStateLocal = 3
	if product.query(product.code, "SavecraftScopedRemovalV1") != installStateLocal {
		return ErrMSIUpgradeRequired
	}
	return nil
}

func featureState(product, feature string) int32 {
	// Match the WiX per-user installation for this user only.
	const userUnmanaged = 2 // MSIINSTALLCONTEXT_USERUNMANAGED
	query := windows.NewLazySystemDLL("msi.dll").NewProc("MsiQueryFeatureStateExW")
	if query.Find() != nil {
		return 0
	}
	code, err := windows.UTF16PtrFromString(product)
	if err != nil {
		return 0
	}
	name, err := windows.UTF16PtrFromString(feature)
	if err != nil {
		return 0
	}
	var state int32
	// The synchronous call takes two UTF-16 inputs and an INSTALLSTATE output.
	//nolint:errcheck,gosec // MSI returns status directly and retains none of these pointers.
	result, _, _ := query.Call(
		uintptr(unsafe.Pointer(code)), 0, userUnmanaged,
		uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&state)),
	)
	if result == uintptr(windows.ERROR_UNKNOWN_FEATURE) {
		return -1 // INSTALLSTATE_UNKNOWN, distinct from a failed query
	}
	if result != 0 {
		return 0
	}
	return state
}

func checkProcesses(install string, mode processCheck) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		name := windows.UTF16ToString(entry.ExeFile[:])
		if entry.ProcessID != windows.GetCurrentProcessId() &&
			windowsComponent(name) {
			image, own, identityErr := processIdentity(entry.ProcessID, install)
			if identityErr != nil {
				return fmt.Errorf("cannot verify Savecraft process: %w", identityErr)
			}
			if imageErr := checkImage(install, image, own, mode); imageErr != nil {
				return imageErr
			}
		}
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return err
	}
	return nil
}

func processIdentity(pid uint32, install string) (string, bool, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return "", false, err
	}
	defer windows.CloseHandle(h)
	var path [32768]uint16
	size := uint32(len(path))
	if err := windows.QueryFullProcessImageName(h, 0, &path[0], &size); err != nil {
		return "", false, err
	}
	image := windows.UTF16ToString(path[:size])
	if !strings.EqualFold(filepath.Dir(image), install) {
		return image, false, nil
	}
	var token windows.Token
	if err := windows.OpenProcessToken(h, windows.TOKEN_QUERY, &token); err != nil {
		return "", false, err
	}
	defer token.Close()
	owner, err := token.GetTokenUser()
	if err != nil {
		return "", false, err
	}
	self, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", false, err
	}
	return image, owner.User.Sid.Equals(self.User.Sid), nil
}

// openDirectory rejects reparse points (including mounted folders).
func checkMount(_, _ *os.Root) error { return nil }

func openTarget(dir *os.Root, name string) (*os.File, error) {
	return openRelative(dir, name, windows.GENERIC_READ)
}

// Open without following reparse points, relative to the pinned parent.
// Deny concurrent writers and renames through the identity check.
func openRelative(dir *os.Root, name string, access uint32) (*os.File, error) {
	parent, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	obj, err := windows.NewNTUnicodeString(name)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()),
		ObjectName:    obj,
		Attributes:    windows.OBJ_CASE_INSENSITIVE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var handle windows.Handle
	var status windows.IO_STATUS_BLOCK
	err = windows.NtCreateFile(
		&handle,
		access|windows.SYNCHRONIZE,
		&attrs,
		&status,
		nil,
		0,
		windows.FILE_SHARE_READ,
		windows.FILE_OPEN,
		windows.FILE_OPEN_REPARSE_POINT|windows.FILE_SYNCHRONOUS_IO_NONALERT,
		0,
		0,
	)
	if err != nil {
		return nil, fmt.Errorf("open verified target: %w", err)
	}
	return os.NewFile(uintptr(handle), name), nil
}

func (f removalFile) removeVerified(dir *os.Root, name string) error {
	file, err := openRelative(dir, name, windows.DELETE|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !f.matches(info) {
		return errTargetChanged
	}
	if name == "env" && !info.IsDir() {
		if linked, linkErr := multipleLinks(file); linkErr != nil || linked {
			return errTargetChanged
		}
	}
	deleteFile := byte(1)
	err = windows.SetFileInformationByHandle(windows.Handle(file.Fd()), windows.FileDispositionInfo, &deleteFile, 1)
	if f.info.IsDir() && errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
		return nil
	}
	return err
}
