package svcmgr

import (
	"context"
	"debug/buildinfo"
	"debug/pe"
	_ "embed"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	installer "github.com/joshsymonds/savecraft-client/install/windows"
)

//go:embed package.ps1
var inspectPackage string

// Set by the Windows build from the current WiX definition.
var msiLayout string

const scopedRegistration = "scoped"

// InspectMSI uses the signed setup's embedded package as the authority during
// upgrade. Maintenance and removal compare against the same layout linked
// into their binaries. Only setup may prepare a legacy conversion.
func InspectMSI(system, base, source string) (installer.Registration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	shell := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := exec.CommandContext(ctx, shell, "-NoProfile", "-NonInteractive", "-Command", inspectPackage)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Dir = system
	cmd.WaitDelay = time.Second
	cmd.Env = append(
		os.Environ(),
		"SAVECRAFT_PACKAGE="+source,
		"SAVECRAFT_LAYOUT="+msiLayout,
		"SAVECRAFT_FOLDER="+filepath.Join(base, "Savecraft"),
	)
	out, err := cmd.Output()
	var state struct {
		installer.Registration `json:",inline"`
		DaemonExe              string `json:"daemonExe"`
		TrayExe                string `json:"trayExe"`
	}
	if err != nil || json.Unmarshal(out, &state) != nil || !validRegistration(state.Registration) {
		return installer.Registration{}, errors.New("cannot validate Windows Installer registration")
	}
	if state.Kind == "current" || state.Kind == scopedRegistration {
		dir := filepath.Join(base, "Savecraft")
		if !componentAt(state.Product, state.DaemonExe, filepath.Join(dir, "savecraftd.exe")) ||
			!componentAt(state.Product, state.TrayExe, filepath.Join(dir, "savecraft-tray.exe")) {
			return installer.Registration{}, errors.New("cannot verify registered application paths")
		}
	}
	return state.Registration, nil
}

// ComponentPath automation can omit the path of a missing key file.
// Query the registered destination explicitly in the verified user context.
// The layout check supplies both component GUIDs. CheckSetup separately
// decides whether this operation tolerates a missing file.
func componentAt(product, component, expected string) bool {
	const userUnmanaged = 2
	if _, err := windows.GUIDFromString(component); err != nil {
		return false
	}
	query := windows.NewLazySystemDLL("msi.dll").NewProc("MsiGetComponentPathExW")
	if query.Find() != nil {
		return false
	}
	code, id := windows.StringToUTF16Ptr(product), windows.StringToUTF16Ptr(component)
	var path [32768]uint16
	size := uint32(len(path))
	//nolint:errcheck,gosec // Synchronous MSI query returns INSTALLSTATE directly.
	state, _, _ := query.Call(
		uintptr(unsafe.Pointer(code)), uintptr(unsafe.Pointer(id)), 0, userUnmanaged,
		uintptr(unsafe.Pointer(&path[0])), uintptr(unsafe.Pointer(&size)),
	)
	return size < uint32(len(path)) && validComponentPath(state, windows.UTF16ToString(path[:]), expected)
}

func validComponentPath(state uintptr, path, expected string) bool {
	const (
		broken = 0
		absent = 2
		local  = 3
	)
	if !strings.EqualFold(path, expected) {
		return false
	}
	if state == local {
		return true
	}
	if state != broken && state != absent {
		return false
	}
	_, err := os.Lstat(expected)
	return errors.Is(err, os.ErrNotExist)
}

func validRegistration(r installer.Registration) bool {
	switch r.Kind {
	case "absent":
		return r.Product == ""
	case "legacy", scopedRegistration, "current":
		_, err := windows.GUIDFromString(r.Product)
		return err == nil
	}
	return false
}

// CheckSetup runs the bootstrapper and embedded MSI guard through the same
// ownership checks as CLI removal. Keep both images pinned during apply.
func CheckSetup(base, app, product, action, incoming string, apply func() error) (ImageFloors, error) {
	dir := filepath.Join(base, "Savecraft")
	install, err := inspectWindowsInstall(base, filepath.Join(dir, "savecraftd.exe"), product)
	if err != nil || install.helper {
		return ImageFloors{}, errors.New("cannot verify installation paths")
	}
	return install.checkSetup(app, product, action, incoming, apply)
}

const removeAction = "remove"

func allowMissingResources(action string) bool {
	return action == "repair" || action == removeAction
}

func (install windowsInstall) checkSetup(
	app, product, action, incoming string,
	apply func() error,
) (ImageFloors, error) {
	var floors ImageFloors
	if err := checkProcesses(install.dir, scopedDispatch); err != nil {
		return floors, err
	}
	if err := checkScopedMarker(`Software\Savecraft`, product, action); err != nil {
		return floors, err
	}
	if product != "" {
		marker := int32(3)
		if action == "convert" {
			marker = -1
		}
		// startupEntries already rejected conflicting commands. MSI writes
		// missing Run values during conversion, upgrade and repair.
		if featureState(product, "Main") != 3 || featureState(product, "SavecraftScopedRemovalV1") != marker ||
			(action == "verify" && len(install.present) != len(install.entries)) {
			return floors, errors.New("unexpected Windows Installer or startup registration")
		}
	}
	return install.checkImages(app, product, action, incoming, apply)
}

// Without an MSI, only the installed daemon can remove startup entries.
// A copied CLI may retry profile cleanup once all shared resources are gone.
func (install windowsInstall) requireEmpty(product, action string) bool {
	return product == "" && (action != removeAction || !strings.EqualFold(install.exe, install.daemon))
}

func (install windowsInstall) checkImages(
	app, product, action, incoming string,
	apply func() error,
) (ImageFloors, error) {
	var floors ImageFloors
	requireEmpty := install.requireEmpty(product, action)
	if requireEmpty && len(install.present) != 0 {
		return floors, errors.New("unregistered startup entries")
	}
	requireDaemon := product != "" && !allowMissingResources(action)
	for _, image := range []struct {
		path, command string
		required      bool
	}{
		{install.daemon, "savecraftd", requireDaemon || (product == "" && len(install.present) != 0)},
		// A scoped upgrade has verified the registered tray destination.
		{install.tray, trayCommand, requireDaemon && action != "install"},
	} {
		target, inspectErr := inspectFile(image.path)
		if inspectErr != nil || (target.info != nil && requireEmpty) {
			return floors, errors.New("unexpected installed files")
		}
		if target.info == nil {
			if image.required {
				return floors, errors.New("missing installed executable")
			}
			if image.command == trayCommand && incoming != "" {
				if err := checkMissingTray(app, install.tray, incoming); err != nil {
					return floors, err
				}
			}
			continue
		}
		file, openErr := target.open()
		if openErr != nil {
			return floors, openErr
		}
		defer file.Close()
		if err := checkInstalledImage(file, app, image.command, incoming, &floors); err != nil {
			return floors, err
		}
	}
	if apply != nil {
		return floors, apply()
	}
	return floors, nil
}

// The feature describes MSI state. Only an already scoped product owns
// this value, and only repair or removal can tolerate its loss.
func checkScopedMarker(path, product, action string) error {
	owned := product != "" && action != "convert"
	key, err := registry.OpenKey(registry.CURRENT_USER, path, registry.QUERY_VALUE)
	if err == nil {
		var value uint64
		var kind uint32
		value, kind, err = key.GetIntegerValue("ScopedRemoval")
		if closeErr := key.Close(); closeErr != nil {
			return errors.New("cannot close scoped removal registry key")
		}
		if err == nil && owned && kind == registry.DWORD && value == 1 {
			return nil
		}
	}
	if errors.Is(err, registry.ErrNotExist) && (!owned || allowMissingResources(action)) {
		return nil
	}
	return errors.New("unexpected scoped removal registry value")
}

// A per-user install is still bound to the current SID by the MSI
// registration check. Elevated Windows sessions may create files owned by
// Administrators. Accept that SID only when it is this token's default
// owner, never merely because the caller is a member of the group.
func ownWindowsImage(owner *windows.SID) bool {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil || owner == nil {
		return false
	}
	if owner.Equals(user.User.Sid) {
		return true
	}
	if !token.IsElevated() || !owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) {
		return false
	}
	var info struct {
		sid     *windows.SID
		storage [68]byte // SECURITY_MAX_SID_SIZE (8 + 15 DWORD subauthorities)
	}
	var size uint32
	err = windows.GetTokenInformation(
		token,
		windows.TokenOwner,
		(*byte)(unsafe.Pointer(&info)), // #nosec G103 -- bounded TOKEN_OWNER buffer with native pointer alignment.
		uint32(unsafe.Sizeof(info)),
		&size,
	)
	return err == nil && info.sid != nil && owner.Equals(info.sid)
}

func checkInstalledImage(file *os.File, app, command, incoming string, floors *ImageFloors) error {
	handle := windows.Handle(file.Fd())
	var details windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &details); err != nil || details.NumberOfLinks != 1 {
		return errors.New("cannot verify installed file identity")
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	owner, _, err := sd.Owner()
	if err != nil || !ownWindowsImage(owner) {
		return errors.New("unexpected Windows executable owner")
	}
	exe, err := pe.NewFile(file)
	if err != nil || exe.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || exe.Characteristics&pe.IMAGE_FILE_DLL != 0 {
		return errors.New("expected Windows x64 executable")
	}
	info, err := buildinfo.Read(file)
	if err != nil || !setupImage(info, app, command) {
		return errors.New("unexpected installed application")
	}
	return floors.check(info, command, incoming)
}

// GuardMSI checks the actual destination and registered product before MSI
// can stop processes or change files, including direct /f and /x requests.
func GuardMSI(app string, args []string) (string, error) {
	blocked := errors.New("unexpected Windows Installer operation")
	if len(args) != 8 {
		return "", blocked
	}
	product, version, detected, installed, remove, reinstall, mode, destination := args[0], args[1], args[2], args[3], args[4], args[5], args[6], args[7]
	base, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil || !strings.EqualFold(filepath.Clean(destination), filepath.Join(base, "Savecraft")) {
		return "", blocked
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	r, err := InspectMSI(system, base, "")
	if err != nil {
		return "", err
	}
	action := r.Maintenance(product, version, detected, installed != "", remove != "")
	if action == "" {
		return "", blocked
	}
	if action == removeAction {
		version = ""
	}
	floors, err := CheckSetup(base, app, r.Product, action, version, nil)
	if err != nil || !floors.allows(reinstall, mode) {
		return "", blocked
	}
	if r.Kind == "absent" {
		return "", nil
	}
	return filepath.Join(base, "Savecraft", "savecraft-tray.exe"), nil
}
