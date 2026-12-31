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

	"golang.org/x/sys/windows"

	installer "github.com/joshsymonds/savecraft-client/install/windows"
)

//go:embed package.ps1
var inspectPackage string

// Set by the Windows build from the current WiX definition.
var msiLayout string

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
	cmd.Env = append(os.Environ(), "SAVECRAFT_PACKAGE="+source, "SAVECRAFT_LAYOUT="+msiLayout, "SAVECRAFT_FOLDER="+filepath.Join(base, "Savecraft"))
	out, err := cmd.Output()
	var state installer.Registration
	if err != nil || json.Unmarshal(out, &state) != nil || !validRegistration(state) {
		return state, errors.New("cannot validate Windows Installer registration")
	}
	return state, nil
}

func validRegistration(r installer.Registration) bool {
	switch r.Kind {
	case "absent":
		return r.Product == ""
	case "legacy", "scoped", "current":
		_, err := windows.GUIDFromString(r.Product)
		return err == nil
	}
	return false
}

// CheckSetup is shared by the bootstrapper, the embedded MSI guard and both
// CLI processes. Only repair/removal tolerate missing resources. An existing
// resource must always match. Pin both images during a missing-only recache.
func CheckSetup(base, app, product, action, incoming string, apply func() error) (ImageFloors, error) {
	var floors ImageFloors
	dir := filepath.Join(base, "Savecraft")
	install, err := inspectWindowsInstall(base, filepath.Join(dir, "savecraftd.exe"), product)
	if err != nil || install.helper || checkProcesses(dir, scopedDispatch) != nil {
		return floors, errors.New("cannot verify installation paths or process owners")
	}
	allowMissing := action == "repair" || action == "remove"
	if product == "" {
		if len(install.present) != 0 {
			return floors, errors.New("unregistered startup entries")
		}
	} else {
		marker := int32(3)
		if action == "convert" {
			marker = -1
		}
		if featureState(product, "Main") != 3 || featureState(product, "SavecraftScopedRemovalV1") != marker ||
			(!allowMissing && len(install.present) != len(install.entries)) {
			return floors, errors.New("unexpected Windows Installer or startup registration")
		}
	}
	for path, command := range map[string]string{install.daemon: "savecraftd", install.tray: "savecraft-tray"} {
		target, inspectErr := inspectFile(path)
		if inspectErr != nil || (target.info == nil && product != "" && !allowMissing) || (target.info != nil && product == "") {
			return floors, errors.New("unexpected installed files")
		}
		if target.info == nil {
			continue
		}
		file, openErr := target.open()
		if openErr != nil {
			return floors, openErr
		}
		defer file.Close()
		if err := checkInstalledImage(file, app, command, incoming, &floors); err != nil {
			return floors, err
		}
	}
	if apply != nil {
		return floors, apply()
	}
	return floors, nil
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
	self, userErr := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || userErr != nil || owner == nil || !owner.Equals(self.User.Sid) {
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
	if action == "remove" {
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
