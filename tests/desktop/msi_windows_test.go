//go:build savecraft_fixture

package desktop_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

// Send the resume notification only to the installed daemon's message-only
// window. Keep the socket live so a missing resume handler fails the test.
func (f *fixture) resumeWindows(t *testing.T) {
	t.Helper()
	var status struct{ PID uint32 }
	f.wait(t, "/status", func(code int, b []byte) bool {
		return code == http.StatusOK && json.Unmarshal(b, &status) == nil && status.PID != 0
	})
	user32 := windows.NewLazySystemDLL("user32.dll")
	find := user32.NewProc("FindWindowExW")
	owner := user32.NewProc("GetWindowThreadProcessId")
	class, err := windows.UTF16PtrFromString("SavecraftPower")
	check(t, err)
	var hwnd uintptr
	for {
		hwnd, _, _ = find.Call(^uintptr(2), hwnd, uintptr(unsafe.Pointer(class)), 0)
		if hwnd == 0 {
			t.Fatal("installed daemon has no power window")
		}
		var pid uint32
		_, _, _ = owner.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
		if pid == status.PID {
			break
		}
	}
	proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, status.PID)
	check(t, err)
	defer windows.CloseHandle(proc)
	path := make([]uint16, 32768)
	size := uint32(len(path))
	check(t, windows.QueryFullProcessImageName(proc, 0, &path[0], &size))
	if !strings.EqualFold(f.bin, windows.UTF16ToString(path[:size])) {
		t.Fatal("unexpected power window owner")
	}
	// WM_POWERBROADCAST / PBT_APMRESUMEAUTOMATIC
	if ok, _, postErr := user32.NewProc("PostMessageW").Call(hwnd, 0x218, 0x12, 0); ok == 0 {
		t.Fatal(postErr)
	}
}

func TestMSILifecycle(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" || os.Getenv("RUNNER_ENVIRONMENT") != "github-hosted" ||
		os.Getenv("RUNNER_ARCH") != "X64" {
		t.Fatal("requires a disposable hosted Windows x64 runner")
	}
	t.Chdir("../..")
	for _, key := range []string{"APPDATA", "LOCALAPPDATA"} {
		base := os.Getenv(key)
		if _, err := os.Lstat(filepath.Join(base, "Savecraft")); !filepath.IsAbs(base) || !os.IsNotExist(err) {
			t.Fatal("requires a fresh profile")
		}
	}
	for _, pair := range os.Environ() {
		if strings.HasPrefix(strings.ToUpper(pair), "SAVECRAFT_") {
			t.Fatal("unexpected Savecraft setting")
		}
	}
	f := prepare(t, "")
	f.bin = filepath.Join(os.Getenv("LOCALAPPDATA"), "Savecraft", "savecraftd.exe")
	home, err := os.UserHomeDir()
	check(t, err)
	f.home = home
	dir, err := os.MkdirTemp(home, "Synthetic Games ")
	check(t, err)
	f.save = filepath.Join(dir, "slot.sav")
	port := strings.TrimPrefix(f.api, "http://localhost:")
	msi, err := filepath.Abs("dist/savecraft.msi")
	check(t, err)
	// The placeholder payloads in layout.sh are independent of the fixture version.
	fingerprint, err := exec.CommandContext(t.Context(), "bash", "install/windows/layout.sh").Output()
	check(t, err)
	layout := strings.TrimSpace(string(fingerprint))
	install := func(action, version string) {
		t.Helper()
		if version != "" {
			tray := exec.CommandContext(
				t.Context(), "just", "build-tray", "windows", "amd64", "savecraft", port, f.URL, version,
			)
			tray.Env = append(os.Environ(), "SAVECRAFT_MSI_LAYOUT="+layout)
			run(t, tray)
			f.buildDaemon(t, version, "dist/savecraft-daemon-windows-amd64.exe")
			run(t, exec.CommandContext(t.Context(), "just", "build-msi", version))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
		defer cancel()
		log := filepath.Join(t.TempDir(), "install.log")
		if err := exec.CommandContext(ctx, "msiexec.exe", action, msi, "/qn", "/norestart", "/l*v!", log).
			Run(); err != nil {
			// Log installer action results only. Verbose property dumps
			// can include the disposable profile and environment.
			data, readErr := os.ReadFile(log)
			t.Logf("installer log bytes=%d error=%v", len(data), readErr)
			for line := range strings.SplitSeq(strings.ReplaceAll(string(data), "\x00", ""), "\n") {
				if strings.Contains(line, "Return value 3") || strings.Contains(line, "returned actual error code") ||
					strings.HasPrefix(line, "Action ended") || strings.Contains(line, "MainEngineThread is returning") {
					t.Log(strings.TrimSpace(line))
				}
			}
			logs, _ := filepath.Glob(filepath.Join(filepath.Dir(f.bin), "startup*.log"))
			for _, path := range logs {
				body, readErr := os.ReadFile(path)
				t.Logf("%s: %s (%v)", filepath.Base(path), body, readErr)
			}
			t.Fatalf("MSI %s %s: %v", action, version, err)
		}
	}
	install("/i", "1.0.0")
	f.uploads(t, func() { f.resumeWindows(t) })
	// Exercise the linked maintenance contract against a running installation
	// separately so failures here are distinguishable from MSI error 1603.
	base := os.Getenv("LOCALAPPDATA")
	inspect := exec.CommandContext(
		t.Context(),
		"powershell.exe",
		"-NoProfile",
		"-NonInteractive",
		"-File",
		"internal/svcmgr/package.ps1",
	)
	inspect.Env = append(
		os.Environ(),
		"SAVECRAFT_LAYOUT="+layout,
		"SAVECRAFT_FOLDER="+filepath.Dir(f.bin),
	)
	out, err := inspect.CombinedOutput()
	if err != nil {
		t.Fatalf("installed MSI inspection: %v: %s", err, out)
	}
	var reg struct{ Product, Kind string }
	check(t, json.Unmarshal(out, &reg))
	if reg.Kind != "scoped" || reg.Product == "" {
		t.Fatal("unexpected registration after fresh install")
	}
	_, err = svcmgr.CheckSetup(base, "savecraft", reg.Product, "install", "1.1.0", nil)
	check(t, err)
	install("/i", "1.1.0")
	f.restarted(t)
	install("/fa", "")
	f.restarted(t)
	f.checkDownloads(t)
	install("/x", "")
	for _, name := range []string{"savecraftd.exe", "savecraft-tray.exe"} {
		if _, err := os.Lstat(filepath.Join(filepath.Dir(f.bin), name)); !os.IsNotExist(err) {
			t.Fatalf("MSI left %s", name)
		}
	}
	if string(read(t, f.save)) != "slot\noffline" {
		t.Fatal("MSI changed the synthetic save")
	}
}
