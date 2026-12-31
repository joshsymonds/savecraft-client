package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

func TestNew_ClientHasTimeout(t *testing.T) {
	u := New("http://example.com", nil, t.TempDir(), "0.0.0")
	if u.client.Timeout == 0 {
		t.Error("expected non-zero timeout on default client")
	}
	if u.client.Timeout != 120*time.Second {
		t.Errorf("timeout = %v, want 120s", u.client.Timeout)
	}
}

func TestNew_WithHTTPClient(t *testing.T) {
	custom := &http.Client{Timeout: 5 * time.Second}
	u := New("http://example.com", nil, t.TempDir(), "0.0.0", WithHTTPClient(custom))
	if u.client != custom {
		t.Error("WithHTTPClient option not applied")
	}
}

func TestCheck_NewerVersionAvailable(t *testing.T) {
	manifest := Manifest{
		Version: "0.2.0",
		Platforms: map[string]daemon.UpdateInfo{
			"linux-amd64": {
				URL:          "https://example.com/daemon-linux-amd64",
				SignatureURL: "https://example.com/daemon-linux-amd64.sig",
				SHA256:       "abc123",
			},
		},
	}

	pub, priv, _ := signing.GenerateKeypair()
	srv, _ := signedManifestServer(t, priv, manifest)
	u := newTestUpdater(t, srv, pub)

	result, err := u.Check(context.Background(), "0.1.0", "linux-amd64")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil CheckResult")
	}
	if result.Daemon == nil {
		t.Fatal("expected non-nil Daemon info")
	}
	if result.Daemon.Version != "0.2.0" {
		t.Errorf("version = %s, want 0.2.0", result.Daemon.Version)
	}
	if result.Daemon.URL != "https://example.com/daemon-linux-amd64" {
		t.Errorf("url = %s", result.Daemon.URL)
	}
	if result.Daemon.SHA256 != "abc123" {
		t.Errorf("sha256 = %s", result.Daemon.SHA256)
	}
	if result.Tray != nil {
		t.Errorf("expected nil Tray when not in manifest, got %+v", result.Tray)
	}
}

func TestCheck_WithTrayInfo(t *testing.T) {
	manifest := Manifest{
		Version: "0.2.0",
		Platforms: map[string]daemon.UpdateInfo{
			"windows-amd64.exe": {
				URL:          "https://example.com/daemon-windows-amd64.exe",
				SignatureURL: "https://example.com/daemon-windows-amd64.exe.sig",
				SHA256:       "abc123",
			},
		},
		Tray: map[string]daemon.UpdateInfo{
			"windows-amd64.exe": {
				URL:          "https://example.com/tray-windows-amd64.exe",
				SignatureURL: "https://example.com/tray-windows-amd64.exe.sig",
				SHA256:       "def456",
			},
		},
	}

	pub, priv, _ := signing.GenerateKeypair()
	srv, _ := signedManifestServer(t, priv, manifest)
	u := newTestUpdater(t, srv, pub)

	result, err := u.Check(context.Background(), "0.1.0", "windows-amd64.exe")
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if result == nil {
		t.Fatal("expected non-nil CheckResult")
	}
	if result.Daemon == nil {
		t.Fatal("expected non-nil Daemon info")
	}
	if result.Daemon.Version != "0.2.0" {
		t.Errorf("daemon version = %s, want 0.2.0", result.Daemon.Version)
	}
	if result.Tray == nil {
		t.Fatal("expected non-nil Tray info")
	}
	if result.Tray.Version != "0.2.0" {
		t.Errorf("tray version = %s, want 0.2.0", result.Tray.Version)
	}
	if result.Tray.URL != "https://example.com/tray-windows-amd64.exe" {
		t.Errorf("tray url = %s", result.Tray.URL)
	}
	if result.Tray.SHA256 != "def456" {
		t.Errorf("tray sha256 = %s", result.Tray.SHA256)
	}
}

func TestCheck_AlreadyCurrent(t *testing.T) {
	manifest := Manifest{
		Version: "0.1.0",
		Platforms: map[string]daemon.UpdateInfo{
			"linux-amd64": {
				URL:    "https://example.com/daemon",
				SHA256: "abc",
			},
		},
	}

	pub, priv, _ := signing.GenerateKeypair()
	srv, _ := signedManifestServer(t, priv, manifest)
	u := newTestUpdater(t, srv, pub)

	result, err := u.Check(context.Background(), "0.1.0", "linux-amd64")
	if !errors.Is(err, ErrUpToDate) {
		t.Fatalf("Check: got err=%v, want ErrUpToDate", err)
	}
	if result != nil {
		t.Errorf("expected nil for current version, got %+v", result)
	}
}

func TestCheck_PlatformNotFound(t *testing.T) {
	manifest := Manifest{
		Version: "0.2.0",
		Platforms: map[string]daemon.UpdateInfo{
			"darwin-arm64": {
				URL:    "https://example.com/daemon",
				SHA256: "abc",
			},
		},
	}

	pub, priv, _ := signing.GenerateKeypair()
	srv, _ := signedManifestServer(t, priv, manifest)
	u := newTestUpdater(t, srv, pub)

	result, err := u.Check(context.Background(), "0.1.0", "linux-amd64")
	if !errors.Is(err, ErrNoPlatform) {
		t.Fatalf("Check: got err=%v, want ErrNoPlatform", err)
	}
	if result != nil {
		t.Errorf("expected nil for missing platform, got %+v", result)
	}
}

func TestApply_StagesUntilDaemonReady(t *testing.T) {
	pubKey, privKey, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatalf("generate keypair: %v", err)
	}

	binaryData := []byte("#!/bin/sh\necho new-daemon-v0.2.0")
	sig := signing.Sign(privKey, binaryData)
	hash := sha256.Sum256(binaryData)
	hashHex := hex.EncodeToString(hash[:])

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify no Authorization header on downloads
		if r.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Authorization header on download: %s", r.Header.Get("Authorization"))
		}
		switch r.URL.Path {
		case "/binary":
			w.Write(binaryData)
		case "/binary.sig":
			w.Write(sig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	targetDir := t.TempDir()
	binaryPath := filepath.Join(targetDir, "savecraft-daemon")

	// Write an old binary to verify replacement.
	if err := os.WriteFile(binaryPath, []byte("old-binary"), 0o755); err != nil {
		t.Fatalf("write old binary: %v", err)
	}

	u := New(srv.URL, pubKey, cacheDir, "0.1.0", WithHTTPClient(srv.Client()))

	info := &daemon.UpdateInfo{
		Version:      "0.2.0",
		URL:          srv.URL + "/binary",
		SignatureURL: srv.URL + "/binary.sig",
		SHA256:       hashHex,
	}

	if err := u.Apply(context.Background(), info, binaryPath); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	if live, readErr := os.ReadFile(binaryPath); readErr != nil || string(live) != "old-binary" {
		t.Errorf("unconfirmed daemon at startup path: %q %v", live, readErr)
	}
	binaryPath += stageSuffix
	got, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatalf("read replaced binary: %v", err)
	}
	if string(got) != string(binaryData) {
		t.Errorf("binary contents = %q, want %q", got, binaryData)
	}

	if runtime.GOOS != windowsOS {
		stat, err := os.Stat(binaryPath)
		if err != nil {
			t.Fatalf("stat binary: %v", err)
		}
		if stat.Mode().Perm() != 0o700 {
			t.Errorf("binary mode = %v, want 0700", stat.Mode().Perm())
		}
	}
}

func TestApply_SHA256Mismatch(t *testing.T) {
	binaryData := []byte("daemon-binary")

	// A correctly signed binary so verification passes and execution reaches
	// the SHA256 check (signature can never be skipped — epic R3).
	pubKey, privKey, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatalf("generate keypair: %v", err)
	}
	binSig := signing.Sign(privKey, binaryData)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/binary":
			w.Write(binaryData)
		case "/binary.sig":
			w.Write(binSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	targetDir := t.TempDir()
	binaryPath := filepath.Join(targetDir, "savecraft-daemon")

	u := New(srv.URL, pubKey, cacheDir, "0.1.0", WithHTTPClient(srv.Client()))

	info := &daemon.UpdateInfo{
		Version:      "0.2.0",
		URL:          srv.URL + "/binary",
		SignatureURL: srv.URL + "/binary.sig",
		SHA256:       "0000000000000000000000000000000000000000000000000000000000000000",
	}

	err = u.Apply(context.Background(), info, binaryPath)
	if err == nil {
		t.Fatal("expected error for SHA256 mismatch")
	}

	expectedPrefix := "sha256 mismatch"
	if len(err.Error()) < len(expectedPrefix) || err.Error()[:len(expectedPrefix)] != expectedPrefix {
		t.Errorf("error = %q, want prefix %q", err.Error(), expectedPrefix)
	}

	// Binary should NOT exist at target (it should not have been renamed).
	if _, statErr := os.Stat(binaryPath); statErr == nil {
		t.Error("binary should not exist after SHA256 mismatch")
	}
}

func TestApply_BadSignature(t *testing.T) {
	pubKey, _, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatalf("generate keypair: %v", err)
	}

	binaryData := []byte("daemon-binary")
	hash := sha256.Sum256(binaryData)
	hashHex := hex.EncodeToString(hash[:])

	// Generate a different keypair to produce wrong signature.
	_, wrongPrivKey, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatalf("generate wrong keypair: %v", err)
	}
	wrongSig := signing.Sign(wrongPrivKey, binaryData)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/binary":
			w.Write(binaryData)
		case "/binary.sig":
			w.Write(wrongSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	targetDir := t.TempDir()
	binaryPath := filepath.Join(targetDir, "savecraft-daemon")

	u := New(srv.URL, pubKey, cacheDir, "0.1.0", WithHTTPClient(srv.Client()))

	info := &daemon.UpdateInfo{
		Version:      "0.2.0",
		URL:          srv.URL + "/binary",
		SignatureURL: srv.URL + "/binary.sig",
		SHA256:       hashHex,
	}

	applyErr := u.Apply(context.Background(), info, binaryPath)
	if applyErr == nil {
		t.Fatal("expected error for bad signature")
	}

	expected := "signature verification: signature verification failed"
	if applyErr.Error() != expected {
		t.Errorf("error = %q, want %q", applyErr.Error(), expected)
	}
}

func TestReplaceBinary_ReplacesContent(t *testing.T) {
	targetDir := t.TempDir()
	binaryPath := filepath.Join(targetDir, "savecraftd.exe")

	// Write "old" binary.
	if err := os.WriteFile(binaryPath, []byte("old-daemon"), 0o755); err != nil {
		t.Fatalf("write old: %v", err)
	}

	// Write "new" binary to a temp location.
	newBinary := filepath.Join(t.TempDir(), "new-daemon.tmp")
	if err := os.WriteFile(newBinary, []byte("new-daemon-v2"), 0o644); err != nil {
		t.Fatalf("write new: %v", err)
	}

	if err := replaceBinary(newBinary, binaryPath); err != nil {
		t.Fatalf("replaceBinary: %v", err)
	}

	got, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatalf("read replaced: %v", err)
	}
	if string(got) != "new-daemon-v2" {
		t.Errorf("content = %q, want %q", got, "new-daemon-v2")
	}
}

func TestReplaceBinary_WorksWhenTargetDoesNotExist(t *testing.T) {
	targetDir := t.TempDir()
	binaryPath := filepath.Join(targetDir, "savecraftd.exe")

	newBinary := filepath.Join(t.TempDir(), "new-daemon.tmp")
	if err := os.WriteFile(newBinary, []byte("fresh-install"), 0o644); err != nil {
		t.Fatalf("write new: %v", err)
	}

	if err := replaceBinary(newBinary, binaryPath); err != nil {
		t.Fatalf("replaceBinary: %v", err)
	}

	got, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "fresh-install" {
		t.Errorf("content = %q, want %q", got, "fresh-install")
	}
}

func TestComponentCancelledDownload(t *testing.T) {
	u := trayRelease(t, "3", "daemon-only")
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil || pair == nil || pair.Daemon == nil || pair.Tray != nil {
		t.Fatalf("expected daemon-only offer: %+v %v", pair, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = u.Apply(ctx, pair.Daemon, filepath.Join(t.TempDir(), "daemon")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled download: %v", err)
	}
}

func TestCleanupTempFiles_NoErrorOnMissing(t *testing.T) {
	// Should not panic or error on non-existent files.
	cleanupTempFiles(
		filepath.Join(t.TempDir(), "nonexistent-1"),
		filepath.Join(t.TempDir(), "nonexistent-2"),
	)
}

func TestCleanupTempFiles_RemovesExisting(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "temp-file")
	if err := os.WriteFile(tmp, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	cleanupTempFiles(tmp)
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Error("file should have been removed")
	}
}

func TestCheck_DowngradeNotReturned(t *testing.T) {
	manifest := Manifest{
		Version: "0.1.0",
		Platforms: map[string]daemon.UpdateInfo{
			"linux-amd64": {
				URL:    "https://example.com/daemon",
				SHA256: "abc",
			},
		},
	}

	pub, priv, _ := signing.GenerateKeypair()
	srv, _ := signedManifestServer(t, priv, manifest)
	u := newTestUpdater(t, srv, pub)

	// Current version is NEWER than manifest — should not return an update.
	result, err := u.Check(context.Background(), "0.2.0", "linux-amd64")
	if !errors.Is(err, ErrUpToDate) {
		t.Fatalf("Check: got err=%v, want ErrUpToDate", err)
	}
	if result != nil {
		t.Errorf("expected nil for downgrade, got %+v", result)
	}
}

// Exercise the real producer of the categories consumed by TestDiagnosticsUpdateFailure.
func TestApplyDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want daemon.UpdateError
	}{
		{"origin", daemon.ErrUpdateOrigin},
		{"redirect", daemon.ErrUpdateOrigin},
		{"signature", daemon.ErrUpdateSignature},
		{"checksum", daemon.ErrUpdateChecksum},
		{"rollback", daemon.ErrUpdateVersion},
		{"storage", daemon.ErrUpdateStorage},
		{"missing", daemon.ErrUpdateDownload},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			u := trayRelease(t, "3", tc.mode)
			tray := filepath.Join(t.TempDir(), "tray")
			u.SetTrayTarget(tray, nil)
			pair, err := u.Check(t.Context(), "2", windowsPlatform)
			if err != nil {
				t.Fatal(err)
			}
			info := *pair.Daemon
			target := filepath.Join(t.TempDir(), "daemon")
			if tc.mode == "signature" {
				seedPrevious(t, target+".download")
			}
			switch tc.mode {
			case "rollback":
				info.Version = "1"
			case "storage":
				if err := os.Mkdir(target+stageSuffix, 0700); err != nil {
					t.Fatal(err)
				}
			case "missing":
				info.URL += ".missing"
			}
			err = u.Apply(t.Context(), &info, target)
			if tc.mode == "signature" {
				assertPrevious(t, target+".download")
			}
			if step, ok := errors.AsType[daemon.UpdateError](err); !ok || step != tc.want {
				t.Errorf("Apply returned %v, want category %q", err, tc.want)
			}
			if _, err := os.Stat(target + stageSuffix); tc.mode != "storage" && !os.IsNotExist(err) {
				t.Error("failed update left a staged daemon")
			}
			switch tc.mode {
			case "origin", "redirect", "signature", "checksum":
				// Reuse the checked pair for a repair after the daemon advances.
				u.currentVersion = pair.Daemon.Version
				checkTrayDiagnostic(t, u, pair.Tray, tray, tc.mode, tc.want)
			}
		})
	}
}

func checkTrayDiagnostic(
	t *testing.T,
	u *HTTPUpdater,
	info *daemon.UpdateInfo,
	target, mode string,
	want daemon.UpdateError,
) {
	t.Helper()
	hits, ok := u.client.Transport.(*releaseTransport)
	if !ok {
		t.Fatalf("missing recording transport: %T", u.client.Transport)
	}
	before := hits.payload.Load()
	if err := u.Apply(t.Context(), info, target); !errors.Is(err, want) {
		t.Errorf("tray repair returned %v, want category %q", err, want)
	}
	requests := int32(1)
	if mode == "origin" {
		requests = 0
	}
	if hits.foreign.Load() != 0 || before != requests || hits.payload.Load()-before != requests {
		t.Errorf(
			"foreign %d, daemon requests %d, tray requests %d",
			hits.foreign.Load(),
			before,
			hits.payload.Load()-before,
		)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Error("wrote unverified tray")
	}
}
