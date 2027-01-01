package selfupdate

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/signing"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

const (
	stableVersion    = "2.5.4"
	candidateVersion = "2.8.0"
	candidatePath    = "/daemon/v" + candidateVersion + "/manifest.json"
)

type releaseSite struct {
	pub                        ed25519.PublicKey
	mux                        *http.ServeMux
	server                     *httptest.Server
	key                        ed25519.PrivateKey
	offline                    atomic.Bool
	requests, stable, binaries atomic.Int32
}

func newReleaseSite(t *testing.T) *releaseSite {
	t.Helper()
	pub, key, err := signing.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	site := &releaseSite{mux: http.NewServeMux(), key: key, pub: pub}
	site.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		site.requests.Add(1)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.URL.RawQuery != "" {
			t.Error("private data in public update request")
		}
		if strings.HasPrefix(r.URL.Path, "/daemon/manifest.json") {
			site.stable.Add(1)
		}
		if site.offline.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		site.mux.ServeHTTP(w, r)
	}))
	t.Cleanup(site.server.Close)
	return site
}

func (s *releaseSite) updater(t *testing.T, current string) *HTTPUpdater {
	t.Helper()
	u := newTestUpdater(t, s.server, s.pub)
	u.currentVersion = current
	return u
}

func (s *releaseSite) signed(path string, data []byte, corrupt bool) {
	sig := signing.Sign(s.key, data)
	if corrupt {
		sig[0] ^= 1
	}
	s.mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
		if !strings.HasSuffix(path, "manifest.json") {
			s.binaries.Add(1)
		}
		_, _ = w.Write(data)
	})
	s.mux.HandleFunc(path+".sig", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(sig) })
}

func (s *releaseSite) release(t *testing.T, path, version, platform string, corrupt bool) {
	t.Helper()
	component := func(name string) daemon.UpdateInfo {
		file := "/daemon/v" + version + "/" + name
		data := []byte(name + " " + version)
		s.signed(file, data, false)
		url := s.server.URL + file
		return daemon.UpdateInfo{URL: url, SignatureURL: url + ".sig", SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	}
	body, err := json.Marshal(Manifest{Version: version,
		Platforms: map[string]daemon.UpdateInfo{platform: component("daemon")},
		Tray:      map[string]daemon.UpdateInfo{platform: component("tray")},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.signed(path, body, corrupt)
}

func TestVersionedManifestBinding(t *testing.T) {
	for _, tc := range []struct {
		name, version, platform string
		corrupt                 bool
		want                    error
	}{
		{"signed different version", "2.9.0", windowsPlatform, false, daemon.ErrUpdateVersion},
		{"wrong platform", candidateVersion, "linux-arm64", false, ErrNoPlatform},
		{"bad signature", candidateVersion, windowsPlatform, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := newReleaseSite(t)
			site.release(t, candidatePath, tc.version, tc.platform, tc.corrupt)
			u := site.updater(t, stableVersion)
			got, err := u.CheckVersion(t.Context(), stableVersion, windowsPlatform, candidateVersion)
			if err == nil || got != nil || (tc.want != nil && !errors.Is(err, tc.want)) ||
				site.stable.Load() != 0 || site.binaries.Load() != 0 || site.requests.Load() != 2 {
				t.Fatalf("unexpected selection %+v, err %v requests %d", got, err, site.requests.Load())
			}
		})
	}
}

func TestVersionedSelectionAndIndependentStable(t *testing.T) {
	site := newReleaseSite(t)
	site.release(t, candidatePath, candidateVersion, windowsPlatform, false)
	site.release(t, "/daemon/manifest.json", "2.6.0", windowsPlatform, false)
	u := site.updater(t, stableVersion)
	tray := filepath.Join(t.TempDir(), "tray.exe")
	u.SetTrayTarget(tray, nil)
	for _, bad := range []string{"../foo", "9.0+debug", "2.5.3", "9.0.0?private"} {
		if got, err := u.CheckVersion(t.Context(), "1", windowsPlatform, bad); err == nil || got != nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if site.requests.Load() != 0 {
		t.Fatal("requested an unsupported or obsolete manifest")
	}
	offer, err := u.CheckVersion(t.Context(), stableVersion, windowsPlatform, candidateVersion)
	if err != nil || offer.Daemon == nil || offer.Tray == nil {
		t.Fatalf("candidate %+v, error %v", offer, err)
	}
	poll, err := u.Check(t.Context(), stableVersion, windowsPlatform)
	if err != nil || poll.Daemon.Version != "2.6.0" || site.stable.Load() != 2 {
		t.Fatalf("stable %+v, error %v", poll, err)
	}
	if err = u.Apply(t.Context(), offer.Tray, tray); err != nil {
		t.Fatal(err)
	}
	next := site.updater(t, candidateVersion)
	next.cacheDir = u.cacheDir
	next.SetTrayTarget(tray, nil)
	if got, checkErr := next.CheckVersion(
		t.Context(),
		candidateVersion,
		windowsPlatform,
		candidateVersion,
	); got != nil ||
		!errors.Is(checkErr, ErrUpToDate) {
		t.Fatalf("repeated tray install: %+v %v", got, checkErr)
	}
	if err = os.Remove(tray); err != nil {
		t.Fatal(err)
	}
	got, err := next.CheckVersion(t.Context(), candidateVersion, windowsPlatform, candidateVersion)
	if err != nil || got.Tray == nil || got.Daemon != nil {
		t.Fatalf("missing same-release repair: %+v %v", got, err)
	}
}

type noticeSocket struct {
	online chan struct{}
	frames chan wsconn.Frame
}

func (*noticeSocket) Start(context.Context)           {}
func (*noticeSocket) Send([]byte) error               { return nil }
func (s *noticeSocket) Messages() <-chan wsconn.Frame { return s.frames }
func (s *noticeSocket) Connected() <-chan struct{}    { return s.online }
func (*noticeSocket) ForceReconnect()                 {}
func (*noticeSocket) Close() error                    { return nil }
func (*noticeSocket) IsConnected() bool               { return true }

type idleWatcher struct{ daemon.Watcher }

func (idleWatcher) Events() <-chan daemon.FileEvent { return nil }

func TestNoticeSkipsReleasesUsingSignedTarget(t *testing.T) {
	site := newReleaseSite(t)
	site.release(t, candidatePath, candidateVersion, runtime.GOOS+"-"+runtime.GOARCH, false)
	u := site.updater(t, stableVersion)
	socket := &noticeSocket{frames: make(chan wsconn.Frame, 1)}
	cfg := daemon.Config{
		Version:    stableVersion,
		ConfigDir:  t.TempDir(),
		BinaryPath: filepath.Join(t.TempDir(), "daemon"),
	}
	d := daemon.New(cfg, nil, idleWatcher{}, nil, socket, nil, u, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	d.SetUpdateShutdown(cancel)
	frame, err := proto.Marshal(&pb.Message{Payload: &pb.Message_SourceUpdateAvailable{
		SourceUpdateAvailable: &pb.SourceUpdateAvailable{Version: candidateVersion, Url: site.server.URL + "/ignored",
			SignatureUrl: site.server.URL + "/ignored.sig", Sha256: "ignored"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	socket.frames <- wsconn.Frame{Data: frame}
	if err = d.Run(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(cfg.BinaryPath + stageSuffix)
	if err != nil || string(data) != "daemon "+candidateVersion || site.requests.Load() != 4 ||
		site.stable.Load() != 0 || d.Handoff().DaemonVersion != candidateVersion {
		t.Fatalf("staged %q, err %v requests %d handoff %+v", data, err, site.requests.Load(), d.Handoff())
	}
}

func TestDaemonOnlyUpgradeOfflineTrayRecovery(t *testing.T) {
	site := newReleaseSite(t)
	platform := runtime.GOOS + "-" + runtime.GOARCH
	site.release(t, candidatePath, candidateVersion, platform, false)
	site.release(t, "/daemon/manifest.json", stableVersion, platform, false)
	site.offline.Store(true)
	// A legacy daemon handoff provides no notice, journal or retry marker.
	tray := buildInstalledImage(t, "main.releaseVersion="+stableVersion)
	u := site.updater(t, candidateVersion)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	repaired := make(chan struct{})
	u.SetTrayTarget(tray, func(_ context.Context, path string) error {
		if err := publish(path+stageSuffix, path); err != nil {
			return err
		}
		close(repaired)
		return nil
	})
	socket := &noticeSocket{online: make(chan struct{}, 1)}
	cfg := daemon.Config{ConfigDir: t.TempDir(), Version: candidateVersion, TrayBinaryPath: tray}
	d := daemon.New(cfg, nil, idleWatcher{}, nil, socket, nil, u, nil)
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for ctx.Err() == nil {
		if _, failure := d.UpdateStatus(); failure != "" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	site.offline.Store(false)
	socket.online <- struct{}{}
	select {
	case <-repaired:
	case <-ctx.Done():
		t.Fatal("no tray repair on connect")
	}
	data, err := os.ReadFile(tray)
	if err != nil || string(data) != "tray "+candidateVersion || site.stable.Load() != 0 ||
		site.requests.Load() != 5 || site.binaries.Load() != 1 {
		t.Fatalf("tray %q, err %v requests %d", data, err, site.requests.Load())
	}
}

func TestVersionedStagingRunOrder(t *testing.T) {
	const current = "0.0.0-dev.62.dc07b4a"
	const target = "0.0.0-dev.63.1234567"
	site := newReleaseSite(t)
	site.release(t, "/daemon/v"+target+"/manifest.json", target, windowsPlatform, false)
	prod := site.updater(t, stableVersion)
	if _, err := prod.CheckVersion(
		t.Context(),
		stableVersion,
		windowsPlatform,
		target,
	); !errors.Is(
		err,
		daemon.ErrUpdateVersion,
	) {
		t.Fatalf("production accepted staging: %v", err)
	}
	u := site.updater(t, current)
	for _, bad := range []string{"0.0.0-dev.62.9999999", "0.0.0-dev.063.dc07b4a", "0.0.0-dev.63.DC07B4A",
		"0.0.0-dev.63.dc07b4", "0.0.0-dev.1000000000.dc07b4a", "0.0.0-dev.0.dc07b4a"} {
		if got, err := u.CheckVersion(t.Context(), current, windowsPlatform, bad); err == nil || got != nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if site.requests.Load() != 0 {
		t.Fatal("fetched invalid target")
	}
	got, err := u.CheckVersion(t.Context(), current, windowsPlatform, target)
	if err != nil || got.Daemon.Version != target || got.Tray.Version != target {
		t.Fatalf("staging selection %+v %v", got, err)
	}
}
