package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"

	installer "github.com/joshsymonds/savecraft-client/install/windows"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

var app string

func main() {
	silent := false
	for _, arg := range os.Args[1:] {
		switch strings.ToLower(arg) {
		case "/quiet", "/qn":
			silent = true
		case "/norestart":
		default:
			os.Exit(1639)
		}
	}
	if err := setup(silent); err != nil {
		message := "Savecraft setup did not complete. Check that you are using the original Windows login, " +
			"close Savecraft and retry the latest signed installer. " +
			"Check the newest startup*.log in %LOCALAPPDATA%\\Savecraft if startup failed."
		fmt.Fprintln(os.Stderr, message)
		if !silent {
			windows.MessageBox(0, windows.StringToUTF16Ptr(message), windows.StringToUTF16Ptr("Savecraft Setup"), windows.MB_ICONERROR)
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() > 0 {
			os.Exit(exit.ExitCode())
		}
		os.Exit(1603)
	}
}

type bootstrapper struct {
	system, base, source, temp string
	silent, completed          bool
}

func setup(silent bool) error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil || strings.HasPrefix(base, `\\`) {
		return errors.New("local profile required")
	}
	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\SavecraftSetup`))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(mutex)
	resource, err := windows.FindResource(0, windows.ResourceID(1), windows.RT_RCDATA)
	if err != nil {
		return err
	}
	data, err := windows.LoadResourceData(0, resource)
	if err != nil {
		return err
	}
	temp, err := os.MkdirTemp(base, "SavecraftSetup-")
	if err != nil {
		return err
	}
	defer os.Remove(temp)
	source := filepath.Join(temp, app+".msi")
	defer os.Remove(source)
	if err = os.WriteFile(source, data, 0600); err != nil {
		return err
	}
	pin, err := pinPackage(source, sha256.Sum256(data))
	if err != nil {
		return err
	}
	defer pin.Close()
	setup := bootstrapper{system: system, base: base, source: source, temp: temp, silent: silent}
	return installer.Upgrade(setup.read, setup.run)
}

func pinPackage(path string, want [sha256.Size]byte) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), path)
	hash := sha256.New()
	if _, err = io.Copy(hash, f); err != nil || [sha256.Size]byte(hash.Sum(nil)) != want {
		f.Close()
		return nil, errors.New("setup package changed")
	}
	return f, nil
}

func (s *bootstrapper) read() (installer.Registration, error) {
	state, err := svcmgr.InspectMSI(s.system, s.base, s.source)
	if err != nil {
		return state, err
	}
	if state.Kind == "current" && s.completed {
		if _, err := svcmgr.CheckSetup(s.base, app, state.Product, "verify", state.Version, nil); err != nil {
			return state, err
		}
	}
	return state, nil
}

func (s *bootstrapper) run(action string, r installer.Registration) error {
	if action == "convert" {
		if !filepath.IsLocal(r.Filename) || filepath.Base(r.Filename) != r.Filename || !strings.EqualFold(filepath.Ext(r.Filename), ".msi") {
			return errors.New("invalid installer filename")
		}
		digest, err := hex.DecodeString(r.Digest)
		if err != nil || len(digest) != sha256.Size {
			return errors.New("missing package digest")
		}
		path := filepath.Join(s.temp, "update", r.Filename)
		defer os.Remove(filepath.Dir(path))
		defer os.Remove(path)
		pin, err := pinPackage(path, [sha256.Size]byte(digest))
		if err != nil {
			return err
		}
		defer pin.Close()
		_, err = svcmgr.CheckSetup(s.base, app, r.Product, action, r.Version, func() error {
			// REINSTALL only selects previously installed features.
			return s.install(path, "/qn", "REINSTALL=Main", "REINSTALLMODE=vpmus",
				"ADDLOCAL=SavecraftScopedRemovalV1,RefreshDaemon,RefreshTray", "MSIRESTARTMANAGERCONTROL=Disable")
		})
		return err
	}
	floors, err := svcmgr.CheckSetup(s.base, app, r.Product, action, r.Version, nil)
	if err != nil {
		return err
	}
	args := []string{"/passive"}
	if s.silent {
		args[0] = "/qn"
	}
	mode := "omus"
	if floors.Daemon || floors.Tray {
		mode = "pmus"
	}
	if action == "repair" {
		args = append(args, "REINSTALL=ALL")
		mode = "v" + mode
	}
	args = append(args, "REINSTALLMODE="+mode)
	if floors.Refresh() != "" {
		args = append(args, "SAVECRAFT_REFRESH="+floors.Refresh())
	}
	if err := s.install(s.source, args...); err != nil {
		return err
	}
	// A newer unversioned Go binary must survive even the first major
	// upgrade. Refresh its sibling separately from the same signed media.
	if feature := floors.Refresh(); feature != "" {
		if err := s.install(s.source, args[0], "REINSTALL="+feature, "REINSTALLMODE=omus"); err != nil {
			return err
		}
	}
	s.completed = true
	return nil
}

func (s bootstrapper) install(path string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(s.system, "msiexec.exe"), append([]string{"/i", path, "/norestart"}, args...)...)
	cmd.Dir = s.system
	return cmd.Run()
}
