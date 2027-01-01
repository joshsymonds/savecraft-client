package selfupdate

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

func TestComponentActivateInstalledDaemon(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "daemon.exe")
	cmd := exec.CommandContext(ctx, "go", "build", "-ldflags", "-X main.version=2", "-o", path, "./testdata/installed")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build installed daemon: %s %v", out, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	u := signedComponents(t, "2", "daemon-only", data, nil)
	u.currentVersion = "1"
	var r Restart
	u.SetRestart(&r)
	pair, err := u.Check(ctx, "1", windowsPlatform)
	if err != nil || pair.Daemon == nil {
		t.Fatalf("missing daemon offer: %+v %v", pair, err)
	}
	// A version string alone is insufficient, even from readable build metadata.
	other := trayRelease(t, "2", "daemon-only")
	other.currentVersion = "1"
	different, err := other.Check(ctx, "1", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if err = other.Apply(ctx, different.Daemon, path); !errors.Is(err, daemon.ErrUpdateVersion) {
		t.Fatalf("accepted different signed contents for installed version: %v", err)
	}
	forged := *pair.Daemon
	forged.URL += "?different-entry"
	if err = u.Apply(ctx, &forged, path); !errors.Is(err, daemon.ErrUpdateVersion) {
		t.Fatalf("accepted unchecked daemon entry: %v", err)
	}
	if err = u.Apply(ctx, pair.Daemon, path); err != nil {
		t.Fatal(err)
	}
	assertHandoffClean(t, path)
	if err = r.PrepareContext(ctx, path, true); err != nil {
		t.Fatal(err)
	}
	if retry, finishErr := r.Finish(); retry || finishErr != nil {
		t.Fatalf("handoff: %t %v", retry, finishErr)
	}
	if requests, ok := u.client.Transport.(*releaseTransport); !ok || requests.payload.Load() != 0 {
		t.Error("downloaded an already installed daemon")
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) || !matchesDigest(ctx, path, pair.Daemon.SHA256) {
		t.Fatalf("installed daemon was replaced: %v", err)
	}
	assertHandoffClean(t, path)
	assertTargetUnlocked(t, path)
}

func TestComponentDamagedTrayUnavailable(t *testing.T) {
	ctx := t.Context()
	target := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	if err := os.WriteFile(target, []byte{1}, 0o700); err != nil {
		t.Fatal(err)
	}
	u := trayRelease(t, "2", "missing")
	u.SetTrayTarget(target, nil)
	pair, err := u.Check(ctx, "2", windowsPlatform)
	if err != nil || pair.Tray == nil {
		t.Fatalf("missing repair: %+v %v", pair, err)
	}
	if err = u.Apply(ctx, pair.Tray, target); !errors.Is(err, daemon.ErrUpdateDownload) {
		t.Fatalf("expected failed tray download: %v", err)
	}
	next := trayRelease(t, "2", "daemon-only")
	next.cacheDir = u.cacheDir
	next.SetTrayTarget(target, nil)
	got, err := next.Check(ctx, "2", windowsPlatform)
	failure, ok := errors.AsType[*daemon.TrayCheckError](err)
	if got != nil || !ok || failure.Version != "2" || !errors.Is(err, ErrNoPlatform) {
		t.Fatalf("damaged tray lost retry: %+v %v", got, err)
	}
}
