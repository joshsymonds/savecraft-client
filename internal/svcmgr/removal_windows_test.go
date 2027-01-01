package svcmgr

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"

	installer "github.com/joshsymonds/savecraft-client/install/windows"
)

func TestScopedRemovalMarker(t *testing.T) {
	id, err := windows.GenerateGUID()
	if err != nil {
		t.Fatal(err)
	}
	path := `Software\SavecraftTest-` + id.String()
	check := func(state string, missing, valid bool) {
		t.Helper()
		for _, tc := range []struct {
			product, action string
			want            bool
		}{
			{"", "install", missing},
			{"", "remove", missing},
			{"legacy", "convert", missing},
			{"scoped", "install", valid},
			{"scoped", "verify", valid},
			{"scoped", "repair", missing || valid},
			{"scoped", "remove", missing || valid},
		} {
			err := checkScopedMarker(path, tc.product, tc.action)
			if (err == nil) != tc.want {
				t.Errorf("%s, product=%q action=%s: %v", state, tc.product, tc.action, err)
			}
		}
	}
	check("missing key", true, false)
	key, existing, err := registry.CreateKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if err != nil || existing {
		t.Fatalf("create isolated marker key: existing=%v err=%v", existing, err)
	}
	defer registry.DeleteKey(registry.CURRENT_USER, path)
	defer key.Close()
	check("missing value", true, false)
	if err := key.SetDWordValue("ScopedRemoval", 1); err != nil {
		t.Fatal(err)
	}
	check("DWORD 1", false, true)
	if err := key.SetDWordValue("ScopedRemoval", 2); err != nil {
		t.Fatal(err)
	}
	check("DWORD 2", false, false)
	if err := key.SetQWordValue("ScopedRemoval", 1); err != nil {
		t.Fatal(err)
	}
	check("QWORD 1", false, false)
	if err := key.SetStringValue("ScopedRemoval", "1"); err != nil {
		t.Fatal(err)
	}
	check("string 1", false, false)
}

func setupImageModule(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	module := "module github.com/joshsymonds/savecraft-client/cmd\n\ngo 1.26\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(module), 0600); err != nil {
		t.Fatal(err)
	}
	main := []byte("package main\nfunc main() {}\n")
	for _, command := range []string{"savecraftd", "savecraft-tray"} {
		pkg := filepath.Join(dir, command)
		if err := os.Mkdir(pkg, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pkg, "main.go"), main, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func buildSetupImages(t *testing.T, module, output, app, pattern string) {
	t.Helper()
	flags := "-X main.appName=" + app + " -X main.version=1.0.0 -X main.releaseVersion=1.0.0"
	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags", flags, "-o", output, pattern)
	cmd.Dir = module
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build test image: %v\n%s", err, out)
	}
}

func TestUnregisteredRemovalImages(t *testing.T) {
	dir := t.TempDir()
	retry := filepath.Join(dir, "retry.exe")
	installed := windowsInstall{
		daemon: filepath.Join(dir, "savecraftd.exe"),
		tray:   filepath.Join(dir, "savecraft-tray.exe"),
		exe:    retry,
	}
	check := func(name, app, action string, want bool) {
		t.Helper()
		applied := false
		_, err := installed.checkImages(app, "", action, "", func() error {
			applied = true
			return nil
		})
		if applied != want || (err == nil) != want {
			t.Errorf("%s: applied=%v err=%v", name, applied, err)
		}
	}
	check("clean retry", "savecraft", "remove", true)
	installed.present = []string{"Savecraft Daemon", "Savecraft Tray"}
	installed.exe = installed.daemon
	check("orphaned entries", "savecraft", "remove", false)
	module := setupImageModule(t)
	buildSetupImages(t, module, dir, "savecraft", "./...")
	installed.exe = retry
	check("copied CLI", "savecraft", "remove", false)
	installed.exe = installed.daemon
	check("matching pair", "savecraft", "remove", true)
	check("different flavor", "savecraft-staging", "remove", false)
	check("fresh install", "savecraft", "install", false)
	buildSetupImages(t, module, dir, "savecraft-staging", "./savecraft-tray")
	check("foreign tray", "savecraft", "remove", false)
	check("foreign daemon", "savecraft-staging", "remove", false)
}

func markedProduct(code string) msiProduct {
	return msiProduct{code: code, query: func(string, string) int32 { return 3 }}
}

func TestRemovalMSIGuard(t *testing.T) {
	const code = "{11111111-2222-3333-4444-555555555555}"
	for _, tc := range []struct {
		name             string
		first, next      int32
		launch, dispatch bool
	}{
		{"query failure", 0, 0, false, false},
		{"advertised", 1, 1, false, false},
		{"absent", 2, 2, false, false},
		{"source", 4, 4, false, false},
		{"unknown", -1, -1, false, false},
		{"marker removed during handoff", 3, 2, true, false},
		{"query failed during handoff", 3, 0, true, false},
		{"installed locally", 3, 3, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, "savecraftd.exe")
			if err := os.WriteFile(exe, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			state := tc.first
			product := msiProduct{code: code, query: func(got, feature string) int32 {
				if got != code || feature != "SavecraftScopedRemovalV1" {
					t.Fatalf("unexpected query %q %q", got, feature)
				}
				return state
			}}
			var status strings.Builder
			var launched, dispatched bool
			err := product.launchHelper("powershell.exe", dir, exe, &status, func(*exec.Cmd) error {
				launched = true
				return nil
			})
			if launched != tc.launch || errors.Is(err, ErrRemovalPending) != tc.launch {
				t.Fatalf("launched=%v, err=%v", launched, err)
			}
			if !tc.launch {
				files, readErr := os.ReadDir(dir)
				if readErr != nil || len(files) != 1 || files[0].Name() != "savecraftd.exe" || status.Len() != 0 {
					t.Fatal("refusal changed the profile or reported pending")
				}
				if !errors.Is(err, ErrMSIUpgradeRequired) {
					t.Fatalf("missing upgrade guidance: %v", err)
				}
			}
			// A helper must independently refuse an unmarked package, even
			// when no same-name processes were present at preflight.
			state = tc.next
			err = product.runMSI("msiexec.exe", func(_ string, _ ...string) ([]byte, error) {
				dispatched = true
				return nil, nil
			})
			if dispatched != tc.dispatch || (err == nil) != tc.dispatch {
				t.Fatalf("dispatched=%v, err=%v", dispatched, err)
			}
			if err != nil && !errors.Is(err, ErrMSIUpgradeRequired) {
				t.Fatalf("missing upgrade guidance: %v", err)
			}
		})
	}
}

func TestRemovalHandoff(t *testing.T) {
	for _, fail := range []bool{true, false} {
		base := t.TempDir()
		src := filepath.Join(base, "savecraftd.exe")
		if err := os.WriteFile(src, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		var status strings.Builder
		var helper string
		product := markedProduct("fixture-product")
		err := product.launchHelper("powershell.exe", base, src, &status, func(cmd *exec.Cmd) error {
			for _, entry := range cmd.Env {
				if strings.HasPrefix(entry, "SAVECRAFT_HELPER=") {
					helper = strings.TrimPrefix(entry, "SAVECRAFT_HELPER=")
				}
			}
			if filepath.Dir(helper) != base || helper == src {
				t.Fatal("unsafe helper path")
			}
			if b, err := os.ReadFile(helper); err != nil || string(b) != "fixture" {
				t.Fatal("incorrect helper")
			}
			if fail {
				return os.ErrPermission
			}
			return nil
		})
		if fail {
			if !errors.Is(err, os.ErrPermission) || status.Len() != 0 {
				t.Fatalf("launch failure: %v %s", err, status.String())
			}
			if items, err := os.ReadDir(base); err != nil || len(items) != 1 {
				t.Fatal("failed handoff left temporary files")
			}
		} else if !errors.Is(err, ErrRemovalPending) || strings.Contains(status.String(), base) ||
			!strings.HasPrefix(status.String(), `Removal pending. Final status: %LOCALAPPDATA%\Savecraft-removal-`) {
			t.Fatalf("handoff: %v %s", err, status.String())
		}
	}
}

func TestRemovalMSI(t *testing.T) {
	const product = "{11111111-2222-3333-4444-555555555555}"
	for _, r := range []installer.Registration{
		{Kind: "absent"}, {Kind: "scoped", Product: product}, {Kind: "absent", Product: product}, {Kind: "scoped", Product: "unexpected"}, {Kind: "scoped", Product: product + "\n" + product},
	} {
		if validRegistration(r) != (r.Product == "" || r.Kind == "scoped" && r.Product == product) {
			t.Errorf("unexpected decision for %+v", r)
		}
	}
	err := markedProduct(product).runMSI("msiexec.exe", func(name string, args ...string) ([]byte, error) {
		if name != "msiexec.exe" || strings.Join(args, " ") != "/x "+product+" /qn /norestart" {
			t.Fatalf("unexpected command: %s %v", name, args)
		}
		return nil, os.ErrPermission
	})
	if !errors.Is(err, os.ErrPermission) {
		t.Error("lost installer failure")
	}
}

func TestRemovalLockedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := inspectFile(path)
	if err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	err = file.remove()
	windows.CloseHandle(h)
	if err == nil {
		t.Fatal("locked deletion reported success")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "fixture" {
		t.Fatal("locked file not preserved")
	}
	if err := file.remove(); err != nil {
		t.Fatal(err)
	}
}

type installerExitError int

func (code installerExitError) Error() string { return "fixture exit" }
func (code installerExitError) ExitCode() int { return int(code) }

func TestRemovalMSIIncomplete(t *testing.T) {
	for code, want := range map[installerExitError]string{1602: "canceled", 1641: "reboot", 3010: "reboot", 1603: "failed"} {
		product := markedProduct("fixture")
		err := product.runMSI("msiexec.exe", func(_ string, _ ...string) ([]byte, error) { return nil, code })
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%d: %v", code, err)
		}
	}
}

type unavailableOutput struct{}

func (unavailableOutput) Write([]byte) (int, error) { return 0, os.ErrClosed }

func TestRemovalPendingUnavailable(t *testing.T) {
	base := t.TempDir()
	exe := filepath.Join(base, "savecraftd.exe")
	if err := os.WriteFile(exe, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	err := markedProduct("fixture").launchHelper(
		"powershell.exe",
		base,
		exe,
		unavailableOutput{},
		func(*exec.Cmd) error { return nil },
	)
	reports, _ := filepath.Glob(filepath.Join(base, "Savecraft-removal-*.log"))
	if len(reports) != 1 || !errors.Is(err, os.ErrClosed) || errors.Is(err, ErrRemovalPending) ||
		strings.Contains(err.Error(), base) || !strings.Contains(err.Error(), filepath.Base(reports[0])) {
		t.Fatalf("silent handoff: %v", err)
	}
	if data, err := os.ReadFile(reports[0]); err != nil || !strings.Contains(string(data), "Removal pending") {
		t.Fatal("no durable pending status")
	}
}

func TestRemovalProcessIdentity(t *testing.T) {
	exe, exeErr := os.Executable()
	path, own, err := processIdentity(windows.GetCurrentProcessId(), filepath.Dir(exe))
	if err != nil || !own || exeErr != nil || !strings.EqualFold(path, exe) {
		t.Fatalf("current process: %q owner=%v %v", path, own, err)
	}
}

func TestWindowsImageOwner(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	if !ownWindowsImage(user.User.Sid) || ownWindowsImage(nil) ||
		(!system.Equals(user.User.Sid) && ownWindowsImage(system)) {
		t.Fatal("unexpected executable owner decision")
	}
}
