package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/updatefile"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

const windowsPlatform = "windows-amd64"

type releaseTransport struct {
	base             http.RoundTripper
	host             string
	foreign, payload atomic.Int32
}

func (r *releaseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != "https" || req.URL.Host != r.host {
		r.foreign.Add(1)
		return nil, errors.New("unexpected foreign request")
	}
	if req.URL.Path == "/tray" || req.URL.Path == "/daemon" {
		r.payload.Add(1)
	}
	return r.base.RoundTrip(req)
}

func trayRelease(t *testing.T, version, mode string) *HTTPUpdater {
	t.Helper()
	return signedRelease(t, version, mode, []byte("tray "+version))
}

func signedRelease(t *testing.T, version, mode string, binary []byte) *HTTPUpdater {
	t.Helper()
	return signedComponents(t, version, mode, []byte("daemon "+version), binary)
}

func signedComponents(t *testing.T, version, mode string, daemonBinary, trayBinary []byte) *HTTPUpdater {
	t.Helper()
	pub, priv, _ := signing.GenerateKeypair()
	mux := http.NewServeMux()
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	component := func(path string, binary []byte) daemon.UpdateInfo {
		url := srv.URL + path
		info := daemon.UpdateInfo{
			URL:          url,
			SignatureURL: url + ".sig",
			SHA256:       fmt.Sprintf("%x", sha256.Sum256(binary)),
		}
		sig := signing.Sign(priv, binary)
		switch mode {
		case "checksum":
			info.SHA256 = "bad"
		case "signature":
			sig[0] ^= 1
		case "origin":
			info.SignatureURL = "https://invalid.example" + path + ".sig"
		}
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if mode == "missing" && path == "/tray" {
				http.NotFound(w, r)
				return
			}
			if mode == "redirect" {
				http.Redirect(w, r, "http://127.0.0.1:1/blocked", http.StatusFound)
				return
			}
			_, _ = w.Write(binary)
		})
		mux.HandleFunc(path+".sig", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(sig) })
		return info
	}
	m := Manifest{
		Version:   version,
		Platforms: map[string]daemon.UpdateInfo{windowsPlatform: component("/daemon", daemonBinary)},
	}
	if mode != "daemon-only" {
		m.Tray = map[string]daemon.UpdateInfo{windowsPlatform: component("/tray", trayBinary)}
	}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{"/daemon/manifest.json": body, "/daemon/manifest.json.sig": signing.Sign(priv, body)} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(data) })
	}
	u := newTestUpdater(t, srv, pub)
	u.currentVersion = "2"
	u.client.Transport = &releaseTransport{base: u.client.Transport, host: srv.Listener.Addr().String()}
	return u
}

func TestComponentSignedTrayRepairRetry(t *testing.T) {
	u := trayRelease(t, "2", "")
	target := filepath.Join(t.TempDir(), "savecraft-tray.exe")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	activated := 0
	u.SetTrayTarget(
		target,
		func(_ context.Context, path string) error { activated++; return publish(path+stageSuffix, path) },
	)
	check := func() *daemon.UpdateInfo {
		t.Helper()
		result, err := u.Check(t.Context(), "2", windowsPlatform)
		if err != nil || result.Daemon != nil || result.Tray == nil {
			t.Fatalf("tray check: %+v %v", result, err)
		}
		return result.Tray
	}
	info := check()
	if err := u.Apply(t.Context(), info, target); err == nil || activated != 0 {
		t.Error("failed replacement activated")
	}
	if err := os.Remove(target); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"missing", "stale"} {
		if state == "stale" {
			if err := os.WriteFile(target, []byte("old"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		info = check()
		forged := *info
		forged.URL += "?different-entry"
		hits, ok := u.client.Transport.(*releaseTransport)
		if !ok {
			t.Fatalf("missing recording transport: %T", u.client.Transport)
		}
		before := hits.payload.Load()
		if err := u.Apply(t.Context(), &forged, target); err == nil || hits.payload.Load() != before {
			t.Error("accepted changed manifest entry")
		}
		if err := u.Apply(t.Context(), info, target+".daemon"); err == nil {
			t.Error("equal-version daemon accepted")
		}
		if err := u.Apply(t.Context(), info, target); err != nil {
			t.Fatal(err)
		}
		if !matchesDigest(t.Context(), target, info.SHA256) {
			t.Fatalf("bad repair for %s", state)
		}
		if result, err := u.Check(t.Context(), "2", windowsPlatform); result != nil || !errors.Is(err, ErrUpToDate) {
			t.Fatalf("duplicate: %+v %v", result, err)
		}
	}
	if activated != 2 {
		t.Errorf("activated %d times", activated)
	}
}

func TestComponentTrayAheadOfDaemon(t *testing.T) {
	u := trayRelease(t, "3", "")
	target := filepath.Join(t.TempDir(), "tray")
	u.SetTrayTarget(target, nil)
	pair, err := u.Check(t.Context(), "2", windowsPlatform)
	if err != nil || pair.Daemon == nil || pair.Tray == nil {
		t.Fatal("missing release pair")
	}
	if pair.Daemon.URL != u.installURL+"/daemon" || pair.Tray.URL != u.installURL+"/tray" ||
		pair.Daemon.SignatureURL == pair.Tray.SignatureURL || pair.Daemon.SHA256 == pair.Tray.SHA256 {
		t.Fatal("expected distinct signed daemon and tray entries")
	}
	if err = u.Apply(t.Context(), pair.Tray, target); err != nil {
		t.Fatal(err)
	}
	// Daemon failed to advance. A replay of v2 must not repair v3 back to v2.
	replay := trayRelease(t, "2", "")
	replay.cacheDir = u.cacheDir
	replay.SetTrayTarget(target, nil)
	result, err := replay.Check(t.Context(), "2", windowsPlatform)
	if !errors.Is(err, ErrUpToDate) || result != nil {
		t.Fatalf("offered downgrade %+v %v", result, err)
	}
	older := *pair.Tray
	older.Version = "2"
	older.URL = replay.installURL + "/tray"
	older.SignatureURL = replay.installURL + "/tray.sig"
	replay.checkedTray = older
	if err = replay.Apply(t.Context(), &older, target); !errors.Is(err, errTrayOlder) {
		t.Fatal("downgraded tray")
	}
	if !matchesDigest(t.Context(), target, pair.Tray.SHA256) {
		t.Fatal("lost newer tray")
	}
}

type interleavedDownload struct {
	http.RoundTripper
	other func() error
}

func (r interleavedDownload) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/tray.sig" || req.URL.Path == "/daemon.sig" {
		if err := r.other(); err != nil {
			return nil, err
		}
	}
	return r.RoundTripper.RoundTrip(req)
}

func TestComponentTrayFloorDuringDownload(t *testing.T) {
	for _, want := range []daemon.UpdateError{daemon.ErrUpdateStorage, daemon.ErrUpdateVersion} {
		t.Run(string(want), func(t *testing.T) {
			u := trayRelease(t, "3", "")
			target := filepath.Join(t.TempDir(), "tray")
			u.SetTrayTarget(target, func(context.Context, string) error {
				t.Fatal("activated tray despite changed floor")
				return nil
			})
			pair, err := u.Check(t.Context(), "2", windowsPlatform)
			if err != nil || pair.Tray == nil {
				t.Fatalf("missing tray offer: %+v %v", pair, err)
			}
			// Change the journal after preflight, before the signed payload is staged.
			u.client.Transport = interleavedDownload{u.client.Transport, func() error {
				if want == daemon.ErrUpdateStorage {
					return os.MkdirAll(u.trayRecordPath(), 0o700)
				}
				return u.writeTrayRecord(
					updatefile.TrayRecord{TrayFloor: updatefile.TrayFloor{Version: "4", SHA256: "newer"}},
				)
			}}
			if err = u.Apply(t.Context(), pair.Tray, target); !errors.Is(err, want) {
				t.Fatalf("expected %v from the second floor check, got %v", want, err)
			}
		})
	}
}

func TestComponentSharedCache(t *testing.T) {
	a, b := trayRelease(t, "3", ""), trayRelease(t, "4", "")
	b.cacheDir = a.cacheDir
	first, second := filepath.Join(t.TempDir(), "daemon"), filepath.Join(t.TempDir(), "daemon")
	// Use the signed fixture payloads as daemon binaries. Finish another
	// installation's download before returning the first detached signature.
	releaseA, err := a.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	releaseB, err := b.Check(t.Context(), "2", windowsPlatform)
	if err != nil {
		t.Fatal(err)
	}
	a.client.Transport = interleavedDownload{a.client.Transport, func() error {
		return b.Apply(t.Context(), releaseB.Daemon, second)
	}}
	if err = a.Apply(t.Context(), releaseA.Daemon, first); err != nil {
		t.Fatal(err)
	}
	if !matchesDigest(t.Context(), first+stageSuffix, releaseA.Daemon.SHA256) ||
		!matchesDigest(t.Context(), second+stageSuffix, releaseB.Daemon.SHA256) {
		t.Fatal("staged another installation's component")
	}
}

func TestComponentTrayUnavailable(t *testing.T) {
	for _, release := range []string{"1", "2", "3"} {
		t.Run(release, func(t *testing.T) {
			mode := "daemon-only"
			if release == "1" {
				mode = ""
			}
			u := trayRelease(t, release, mode)
			target := filepath.Join(t.TempDir(), "savecraft-tray.exe")
			u.SetTrayTarget(target, nil)
			pair, err := u.Check(t.Context(), "2", windowsPlatform)
			failure, ok := errors.AsType[*daemon.TrayCheckError](err)
			if !ok || failure.Version == "1" || failure.Version == "" {
				t.Fatalf("missing tray lost its retry: %+v %#v", pair, err)
			}
			if release == "3" {
				if pair == nil || pair.Daemon == nil || pair.Tray != nil {
					t.Fatalf("lost independent daemon offer: %+v", pair)
				}
			} else if pair != nil {
				t.Fatalf("unexpected offer: %+v", pair)
			}
		})
	}
}

func TestComponentTrayBehindDaemon(t *testing.T) {
	u := trayRelease(t, "2", "")
	u.currentVersion = "3"
	target := filepath.Join(t.TempDir(), "tray")
	u.SetTrayTarget(target, nil)
	old := []byte("tray 1")
	if err := os.WriteFile(target, old, 0o700); err != nil {
		t.Fatal(err)
	}
	prior := updatefile.TrayRecord{
		TrayFloor: updatefile.TrayFloor{Version: "1", SHA256: fmt.Sprintf("%x", sha256.Sum256(old))},
	}
	if err := u.writeTrayRecord(prior); err != nil {
		t.Fatal(err)
	}
	pair, err := u.Check(t.Context(), "3", windowsPlatform)
	if err != nil || pair == nil || pair.Daemon != nil || pair.Tray == nil || pair.Tray.Version != "2" {
		t.Fatalf("expected independent tray advance: %+v %v", pair, err)
	}
	if err = u.Apply(
		t.Context(),
		pair.Tray,
		target,
	); err != nil ||
		!matchesDigest(t.Context(), target, pair.Tray.SHA256) {
		t.Fatalf("tray upgrade failed: %v", err)
	}
	if got, checkErr := u.Check(t.Context(), "3", windowsPlatform); got != nil || !errors.Is(checkErr, ErrUpToDate) {
		t.Fatalf("repeated tray upgrade: %+v %v", got, checkErr)
	}
}

func TestComponentOversizeTray(t *testing.T) {
	target := filepath.Join(t.TempDir(), "tray")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(target, maxComponentBytes+1); err != nil {
		t.Fatal(err)
	}
	// Digest of maxComponentBytes+1 zero bytes. Even a matching oversized file needs repair.
	if matchesDigest(t.Context(), target, "7ea6ce492b9f2e83db0190808df466a16da53a11f25ba786f46c26821243c687") {
		t.Fatal("hashed and accepted oversized tray")
	}
}

func TestComponentCanceledTrayDigest(t *testing.T) {
	target := filepath.Join(t.TempDir(), "tray")
	seedPrevious(t, target)
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte("old")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if matchesDigest(ctx, target, digest) {
		t.Fatal("completed a canceled tray digest")
	}
	u := &HTTPUpdater{currentVersion: "2", cacheDir: t.TempDir(), trayPath: target}
	m := &Manifest{Version: "2", Tray: map[string]daemon.UpdateInfo{windowsPlatform: {SHA256: digest}}}
	if pair, err := u.selectComponents(ctx, m, "2", windowsPlatform); pair != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("turned cancellation into a repair: %+v %v", pair, err)
	}
}
