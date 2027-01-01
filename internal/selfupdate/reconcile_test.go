package selfupdate

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

func TestComponentObservedFloor(t *testing.T) {
	u := trayRelease(t, "3", "")
	path := filepath.Join(t.TempDir(), "tray")
	u.SetTrayTarget(path, nil)
	if err := os.WriteFile(path, []byte("tray 3"), 0o700); err != nil {
		t.Fatal(err)
	}
	if pair, err := u.Check(t.Context(), "2", windowsPlatform); err != nil || pair.Daemon == nil || pair.Tray != nil {
		t.Fatalf("installed tray: %+v %v", pair, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	replay := trayRelease(t, "2", "")
	replay.cacheDir = u.cacheDir
	replay.SetTrayTarget(path, nil)
	if got, err := replay.Check(
		t.Context(),
		"2",
		windowsPlatform,
	); got != nil ||
		!errors.Is(err, daemon.ErrUpdateVersion) {
		t.Fatalf("offered older tray after disappearance: %+v %v", got, err)
	}
}

func TestComponentInterruptedActivation(t *testing.T) {
	u := trayRelease(t, "3", "")
	path := filepath.Join(t.TempDir(), "tray")
	if err := os.WriteFile(path, []byte("old"), 0o700); err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("interrupted before readiness")
	u.SetTrayTarget(path, func(context.Context, string) error {
		if b, err := os.ReadFile(path); err != nil || string(b) != "old" {
			t.Errorf("published before readiness: %s %v", b, err)
		}
		return interrupted
	})
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if err = u.Apply(t.Context(), pair.Tray, path); !errors.Is(err, interrupted) {
		t.Fatal(err)
	}
	retry := trayRelease(t, "2", "")
	retry.cacheDir = u.cacheDir
	retry.SetTrayTarget(path, nil)
	repair, err := retry.Check(t.Context(), "2", windowsPlatform)
	if err != nil || repair.Tray == nil {
		t.Fatalf("no repair: %+v %v", repair, err)
	}
	if err = retry.Apply(t.Context(), repair.Tray, path); err != nil {
		t.Fatalf("failed activation raised floor: %v", err)
	}
}

func TestComponentResponseBudgets(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
		}
		_, _ = w.Write([]byte("12345"))
	}))
	defer srv.Close()
	u := newTestUpdater(t, srv, nil)
	for _, path := range []string{"/stream", "/fixed"} {
		url := srv.URL + path
		if _, err := u.fetchBytes(t.Context(), url, 4); err == nil {
			t.Error("oversize metadata accepted")
		}
		if b, err := u.fetchBytes(t.Context(), url, 5); err != nil || string(b) != "12345" {
			t.Fatalf("metadata: %s %v", b, err)
		}
	}
}

func TestComponentTruncatedResponse(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "12")
		_, _ = w.Write([]byte("short"))
	}))
	defer srv.Close()

	u := newTestUpdater(t, srv, nil)
	body, err := u.fetchBytes(t.Context(), srv.URL, maxManifestBytes)
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(body) != 0 {
		t.Errorf("truncated metadata returned %q, %v", body, err)
	}
	// The payload follows the same bounded path as the manifest.
	_, err = u.downloadVerified(t.Context(), &daemon.UpdateInfo{URL: srv.URL})
	if !errors.Is(err, io.ErrUnexpectedEOF) || !errors.Is(err, daemon.ErrUpdateDownload) {
		t.Errorf("truncated component returned %v", err)
	}
}

func TestComponentStreamedManifestSignature(t *testing.T) {
	pub, priv, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"version":"0.2.0","platforms":{"linux-amd64":{"sha256":"abc"}}}`)
	sig := signing.Sign(priv, body)
	for _, tc := range []struct {
		name  string
		data  []byte
		valid bool
	}{
		{"short", sig[:len(sig)-1], false},
		{"exact", sig, true},
		{"long", append(sig, 0), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("/daemon/manifest.json", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(body)
			})
			mux.HandleFunc("/daemon/manifest.json.sig", func(w http.ResponseWriter, _ *http.Request) {
				// Send headers first so the reader cannot rely on Content-Length.
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				_, _ = w.Write(tc.data)
			})
			srv := httptest.NewTLSServer(mux)
			defer srv.Close()
			u := newTestUpdater(t, srv, pub)
			got, err := u.Check(t.Context(), "0.1.0", "linux-amd64")
			if tc.valid {
				if err != nil || got == nil || got.Daemon == nil || got.Daemon.Version != "0.2.0" {
					t.Fatalf("expected signed daemon update, got %+v, %v", got, err)
				}
			} else if err == nil || got != nil {
				t.Fatalf("expected rejection of %d-byte signature, got %+v, %v", len(tc.data), got, err)
			}
		})
	}
}

// Interrupt before the activation callback returns. Only deferred cleanup
// runs, so a fresh updater sees the journal as it stood at interruption.
func interruptTray(t *testing.T, u *HTTPUpdater, target string, ready bool) {
	t.Helper()
	const interrupted = "activation interrupted"
	u.SetTrayTarget(target, func(_ context.Context, path string) error {
		if ready {
			if err := publish(path+stageSuffix, path); err != nil {
				return err
			}
		}
		panic(interrupted)
	})
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil || pair.Tray == nil {
		t.Fatalf("missing tray offer: %+v %v", pair, err)
	}
	defer func() {
		if failure := recover(); failure != interrupted {
			t.Fatalf("expected interrupted activation, got %v", failure)
		}
	}()
	if err = u.Apply(t.Context(), pair.Tray, target); err != nil {
		t.Fatal(err)
	}
}

func TestComponentTrayCommitInterrupted(t *testing.T) {
	u := trayRelease(t, "3", "")
	target := filepath.Join(t.TempDir(), "tray")
	interruptTray(t, u, target, true)

	next := trayRelease(t, "3", "")
	next.cacheDir = u.cacheDir
	next.SetTrayTarget(target, nil)
	pair, err := next.Check(t.Context(), "2", windowsPlatform)
	if err != nil || pair.Tray == nil {
		t.Fatalf("forgot interrupted activation: %+v %v", pair, err)
	}
	if err = next.Apply(t.Context(), pair.Tray, target); err != nil {
		t.Fatal(err)
	}
	if got, checkErr := next.Check(t.Context(), "2", windowsPlatform); checkErr != nil || got.Tray != nil {
		t.Fatalf("repeated confirmed activation %+v %v", got, checkErr)
	}
}

func TestComponentTrayFloorAtActivation(t *testing.T) {
	u := trayRelease(t, "3", "")
	target := filepath.Join(t.TempDir(), "tray")
	activated := false
	var blocker string
	u.SetTrayTarget(target, func(_ context.Context, path string) error {
		if err := publish(path+stageSuffix, path); err != nil {
			return err
		}
		activated = true
		blocker = u.trayRecordPath() + ".tmp"
		return os.Mkdir(blocker, 0o700)
	})
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	if err = u.Apply(t.Context(), pair.Tray, target); !activated || err == nil {
		t.Fatalf("expected failure recording confirmation: %t %v", activated, err)
	}
	for _, name := range []string{blocker, target} {
		if err = os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	replay := trayRelease(t, "2", "")
	replay.cacheDir = u.cacheDir
	replay.SetTrayTarget(target, nil)
	got, checkErr := replay.Check(t.Context(), "2", windowsPlatform)
	if !errors.Is(checkErr, daemon.ErrUpdateVersion) || got != nil {
		t.Fatalf("lost published floor: %+v %v", got, checkErr)
	}
}

func TestComponentTrayJournalFailures(t *testing.T) {
	u := trayRelease(t, "3", "")
	target := filepath.Join(t.TempDir(), "tray")
	u.SetTrayTarget(target, func(context.Context, string) error {
		t.Fatal("activated with no durable rollback protection")
		return nil
	})
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	blocker := u.trayRecordPath() + ".tmp"
	if err = os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = u.Apply(t.Context(), pair.Tray, target); !errors.Is(err, daemon.ErrUpdateStorage) {
		t.Fatalf("missing journal storage diagnostic: %v", err)
	}
	if err = os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	// The journal survived a publish, followed by another interruption
	// while staging a retry. The v3 floor must survive both.
	floor := releaseFloor(pair.Tray)
	if err = u.writeTrayRecord(updatefile.TrayRecord{Pending: &floor}); err != nil {
		t.Fatal(err)
	}
	interruptTray(t, u, target, false)
	other := trayRelease(t, "2", "")
	other.cacheDir = u.cacheDir
	other.SetTrayTarget(target, nil)
	got, checkErr := other.Check(t.Context(), "2", windowsPlatform)
	if !errors.Is(checkErr, daemon.ErrUpdateVersion) || got != nil {
		t.Fatalf("lost floor during retry: %+v %v", got, checkErr)
	}
}

func TestComponentTrayLegacyFloor(t *testing.T) {
	u := trayRelease(t, "2", "")
	u.SetTrayTarget(filepath.Join(t.TempDir(), "tray"), nil)
	legacy := filepath.Join(u.cacheDir, "tray-release.json")
	if err := os.WriteFile(legacy, []byte(`{"version":"3","sha256":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := u.Check(t.Context(), "2", windowsPlatform); got != nil || !errors.Is(err, daemon.ErrUpdateVersion) {
		t.Fatalf("lost legacy floor: %+v %v", got, err)
	}
}

func TestComponentBrokenJournalKeepsDaemon(t *testing.T) {
	u := trayRelease(t, "3", "")
	u.SetTrayTarget(filepath.Join(t.TempDir(), "tray"), nil)
	if err := os.WriteFile(filepath.Join(u.cacheDir, "tray-release.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if pair == nil || pair.Daemon == nil || pair.Daemon.Version != "3" || pair.Tray != nil ||
		!errors.Is(err, daemon.ErrUpdateVersion) {
		t.Fatalf("expected independent daemon and tray error: %+v %v", pair, err)
	}
	failure, ok := errors.AsType[*daemon.TrayCheckError](err)
	if !ok || failure.Version != "3" {
		t.Fatalf("lost failure identity: %v", err)
	}
	path := filepath.Join(t.TempDir(), "daemon")
	if err = u.Apply(
		t.Context(),
		pair.Daemon,
		path,
	); err != nil ||
		!matchesDigest(t.Context(), path+stageSuffix, pair.Daemon.SHA256) {
		t.Fatalf("daemon blocked by tray journal: %v", err)
	}
}

// Each release recipe sets only its own version field.
func buildInstalledImage(t *testing.T, flag string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "installed.exe")
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(
		src,
		[]byte("package main\nvar version,releaseVersion string\nfunc main() {}"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags", "-s -w -X "+flag, "-o", path, src)
	if out, buildErr := cmd.CombinedOutput(); buildErr != nil {
		t.Fatalf("build fixture: %s %v", out, buildErr)
	}
	return path
}

func TestComponentInstalledVersion(t *testing.T) {
	u := trayRelease(t, "3", "")
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	// A second installation publishes v4 after the first selected v3.
	daemonPath := buildInstalledImage(t, "main.version=4")
	if err = u.Apply(t.Context(), pair.Daemon, daemonPath); !errors.Is(err, daemon.ErrUpdateVersion) {
		t.Errorf("stale daemon staged over v4: %v", err)
	}
	if _, err = os.Stat(daemonPath + stageSuffix); !os.IsNotExist(err) {
		t.Error("stale daemon stage")
	}
	path := buildInstalledImage(t, "main.releaseVersion=4")
	u.SetTrayTarget(path, nil)
	if got, checkErr := u.Check(t.Context(), "3", windowsPlatform); got != nil || !errors.Is(checkErr, ErrUpToDate) {
		t.Fatalf("existing v4 tray: %+v %v", got, checkErr)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	replay := trayRelease(t, "3", "")
	replay.cacheDir = u.cacheDir
	replay.SetTrayTarget(path, nil)
	if got, checkErr := replay.Check(
		t.Context(),
		"3",
		windowsPlatform,
	); got != nil ||
		!errors.Is(checkErr, daemon.ErrUpdateVersion) {
		t.Fatalf("missing v4 tray: %+v %v", got, checkErr)
	}
	// The observed version permits a repair with the matching signed release.
	repair := trayRelease(t, "4", "")
	repair.cacheDir = u.cacheDir
	repair.SetTrayTarget(path, nil)
	offered, checkErr := repair.Check(t.Context(), "4", windowsPlatform)
	if checkErr != nil || offered == nil || offered.Tray == nil {
		t.Fatalf("missing v4 repair: %+v %v", offered, checkErr)
	}
	if err = repair.Apply(
		t.Context(),
		offered.Tray,
		path,
	); err != nil ||
		!matchesDigest(t.Context(), path, offered.Tray.SHA256) {
		t.Fatalf("repair failed: %v", err)
	}
}

func TestComponentOversizeJournal(t *testing.T) {
	u := trayRelease(t, "2", "")
	u.SetTrayTarget(filepath.Join(t.TempDir(), "tray"), nil)
	for _, path := range []string{filepath.Join(u.cacheDir, "tray-release.json"), u.trayRecordPath()} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, updatefile.MaxTrayJournalBytes+1); err != nil {
			t.Fatal(err)
		}
		if pair, err := u.Check(
			t.Context(),
			"2",
			windowsPlatform,
		); pair != nil ||
			!errors.Is(err, updatefile.ErrJournalSize) {
			t.Fatalf("oversized journal: %+v %v", pair, err)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestComponentIncompleteTrayRestore(t *testing.T) {
	u := trayRelease(t, "2", "")
	target := filepath.Join(t.TempDir(), "tray")
	u.SetTrayTarget(target, nil)
	pending := updatefile.TrayFloor{Version: "3", SHA256: "pending"}
	if err := u.writeTrayRecord(updatefile.TrayRecord{Pending: &pending}); err != nil {
		t.Fatal(err)
	}
	// The rollback marker exists, but the restore rename has not consumed
	// the backup yet. Never authorize an older release in this state.
	seedPrevious(t, target+".rollback"+stageSuffix)
	if err := os.WriteFile(target+stageSuffix, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	u.cleanupInterruptedTray()
	if got, err := u.Check(t.Context(), "2", windowsPlatform); got != nil || !errors.Is(err, daemon.ErrUpdateVersion) {
		t.Fatalf("lost published floor during restore: %+v %v", got, err)
	}
}

func interruptedTrayLink(t *testing.T) (*HTTPUpdater, updatefile.TrayRecord) {
	t.Helper()
	target := filepath.Join(t.TempDir(), "tray.exe")
	seedPrevious(t, target)
	u := trayRelease(t, "3", "")
	u.SetTrayTarget(target, nil)
	prior := updatefile.TrayRecord{TrayFloor: updatefile.TrayFloor{Version: "2"}, Observed: true}
	if err := u.writeTrayRecord(prior); err != nil {
		t.Fatal(err)
	}
	interruptTray(t, u, target, false)
	if err := os.Link(target, target+rollbackSuffix); err != nil {
		t.Fatal(err)
	}
	return u, prior
}

func TestComponentInterruptedTrayLink(t *testing.T) {
	u, prior := interruptedTrayLink(t)
	target := u.trayPath
	// The old tray is still live. Removing the stage before settling the
	// journal would turn the abandoned v3 attempt into a published floor.
	retry := trayRelease(t, "2", "")
	retry.cacheDir = u.cacheDir
	retry.SetTrayTarget(target, nil)
	if runtime.GOOS != windowsOS {
		retry.cleanupInterruptedTray()
	}
	assertPrevious(t, target)
	if record, err := retry.readTrayRecord(); err != nil || record != prior {
		t.Fatalf("lost prior tray floor: %+v %v", record, err)
	}
	assertHandoffClean(t, target)
	got, err := retry.Check(t.Context(), "2", windowsPlatform)
	if err != nil || got == nil || got.Tray == nil {
		t.Fatalf("unpublished v3 blocked repair: %+v %v", got, err)
	}
}

func TestComponentPreserveTrayRecovery(t *testing.T) {
	target := filepath.Join(t.TempDir(), "tray.exe")
	seedPrevious(t, target)
	seedPrevious(t, target+stageSuffix)
	seedPrevious(t, target+rollbackSuffix)
	u := trayRelease(t, "3", "")
	u.SetTrayTarget(target, nil)
	u.cleanupInterruptedTray()
	// Equal contents alone do not identify an abandoned hard link.
	assertPrevious(t, target+rollbackSuffix)
	assertPrevious(t, target+stageSuffix)

	if err := os.Remove(target + rollbackSuffix); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(target, target+rollbackSuffix); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target+stageSuffix, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	u.cleanupInterruptedTray()
	if published, err := updatefile.TrayPublished(target); err != nil || !published {
		t.Fatalf("cleanup erased unfinished restore: %t %v", published, err)
	}
	assertPrevious(t, target+rollbackSuffix)
}

func TestComponentInterruptedTrayCheckpointFailure(t *testing.T) {
	u, prior := interruptedTrayLink(t)
	if err := os.Mkdir(u.trayRecordPath()+".tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	u.cleanupInterruptedTray()
	if _, err := os.Lstat(u.trayPath + rollbackSuffix); !os.IsNotExist(err) {
		t.Errorf("abandoned rollback link: %v", err)
	}
	if record, err := u.readTrayRecord(); err != nil || record != prior {
		t.Fatalf("lost unpublished stage evidence: %+v %v", record, err)
	}
}
