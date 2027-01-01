package desktop_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/joshsymonds/savecraft-client/internal/localapi"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

func (f *fixture) start(t *testing.T) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	log, err := os.CreateTemp(t.TempDir(), "daemon")
	check(t, err)
	cmd := exec.CommandContext(ctx, f.bin, "run")
	cmd.Env = f.env
	cmd.Dir = f.home
	cmd.Stderr = log
	cmd.Stdout = log
	check(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		cancel()
		<-done
		log.Close()
		if t.Failed() {
			t.Log(string(read(t, log.Name())))
		}
	})
	return func() {
		client, err := localapi.NewProfileClient(f.api, "savecraft")
		check(t, err)
		check(t, client.Shutdown(t.Context()))
		select {
		case err := <-done:
			check(t, err)
		case <-time.After(15 * time.Second):
			t.Fatal("shutdown timed out")
		}
	}
}

func (f *fixture) wait(t *testing.T, path string, match func(int, []byte) bool) {
	t.Helper()
	client := http.Client{Timeout: time.Second}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, f.api+path, nil)
	check(t, err)
	if path == "/boot" || path == "/link" || path == "/logs" {
		profile, profileErr := localapi.ProfileID("savecraft")
		check(t, profileErr)
		if profile != "" {
			req.Header.Set("X-Savecraft-Profile", profile)
		}
	}
	var last []byte
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		resp, err := client.Do(req)
		if err != nil {
			continue
		}
		last, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		if err == nil && json.Valid(last) && match(resp.StatusCode, last) {
			return
		}
	}
	t.Fatalf("timed out waiting on %s", path)
}

func clearedLink(status int, b []byte) bool {
	var link localapi.LinkResponse
	return status == http.StatusNotFound && json.Unmarshal(b, &link) == nil &&
		link.Error != "" && link.LinkCode == "" && link.LinkURL == "" && link.ExpiresAt == ""
}

func (f *fixture) verifyOffer(t *testing.T) {
	t.Helper()
	f.wait(t, "/link", func(status int, b []byte) bool {
		var link localapi.LinkResponse
		return status == http.StatusOK && json.Unmarshal(b, &link) == nil &&
			link.ValidAt(time.Now()) && link.LinkCode == code && strings.HasSuffix(link.LinkURL, "/link/"+code)
	})
}

func (f *fixture) cleanLogs(b []byte) bool {
	var logs localapi.LogsResponse
	if json.Unmarshal(b, &logs) != nil || len(logs.Entries) == 0 {
		return false
	}
	// Inspect decoded keys and values, including attributes and unknown fields.
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		item, err := dec.Token()
		if err != nil {
			return err == io.EOF
		}
		if value, ok := item.(string); ok {
			for _, v := range []string{code, token, source, f.home, "slot.sav"} {
				if strings.Contains(value, v) {
					return false
				}
			}
		}
	}
}

func (f *fixture) verifyLinked(t *testing.T) {
	t.Helper()
	f.wait(t, "/boot", func(status int, b []byte) bool {
		var boot localapi.BootResponse
		return status == http.StatusOK && json.Unmarshal(b, &boot) == nil && boot.Linked
	})
	f.wait(t, "/link", clearedLink)
	if f.registrations.Load() != 1 {
		t.Fatal("unexpected re-registration")
	}
}

func (f *fixture) remove(t *testing.T, configRoot string) {
	t.Helper()
	sentinel := filepath.Join(f.home, "shared", "keep")
	write(t, sentinel, []byte("keep"))
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, f.bin, "uninstall")
	cmd.Env = f.env
	if f.guest == "" {
		cmd.Args = append(cmd.Args, "--no-service")
		tools := t.TempDir()
		bash, err := exec.LookPath("bash")
		check(t, err)
		// Never contact the host's service manager, including when the test fails.
		stub := filepath.Join(tools, "systemctl")
		write(t, stub, []byte("#!"+bash+`
case "$1 $2" in
  "--user show") printf '%s\n' LoadState=not-found FragmentPath= ActiveState=inactive DropInPaths= ;;
  "--user is-active") echo inactive; exit 3 ;;
  *) exit 1 ;;
esac
`))
		check(t, os.Chmod(stub, 0700))
		cmd.Env = append(slices.Clone(f.env), "PATH="+tools)
	}
	cmd.Dir = f.home
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	check(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); close(done) }()
	defer func() { cancel(); <-done }()
	want := "Server confirmed source removal"
	if f.offline.Load() {
		want = "remote removal unconfirmed"
	} else {
		select {
		case c := <-f.clients:
			defer c.CloseNow()
			receive(t, c, "DeregisterSource", func(m *pb.Message) bool { return m.GetDeregisterSource() != nil })
			c.Close(websocket.StatusNormalClosure, "source removed")
		case err := <-done:
			t.Fatalf("uninstall exited before deregistration: %v: %s", err, &output)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("uninstall: %v: %s", err, &output)
	}
	if !bytes.Contains(output.Bytes(), []byte(want)) {
		t.Fatalf("incorrect deregistration status: %s", &output)
	}
	if string(read(t, sentinel)) != "keep" || string(read(t, f.save)) != "slot\noffline" {
		t.Fatal("unrelated data changed")
	}
	for _, path := range []string{f.bin, filepath.Join(configRoot, "savecraft", "env")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("expected removal of %s: %v", path, err)
		}
	}
}

func TestInstalledLifecycle(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		t.Skip("desktop targets")
	}
	t.Chdir("../..")
	f := prepare(t, "")
	f.install(t, "1.0.0")
	stop := f.start(t)
	f.uploads(t, nil)
	stop()
	for _, version := range []string{"1.1.0", ""} {
		f.install(t, version)
		stop = f.start(t)
		f.restarted(t)
		stop()
	}
	f.checkDownloads(t)
	if runtime.GOOS == "linux" {
		verify := f.mixedCache(t)
		f.remove(t, filepath.Join(f.home, ".config"))
		verify()
		f.offlineMigration(t)
	}
}

func (f *fixture) uploads(t *testing.T, resume func()) {
	t.Helper()
	dir := filepath.Dir(f.save)
	f.verifyOffer(t)
	c := f.connect(t, "1.0.0", dir)
	receive(t, c, "empty folder watch", func(m *pb.Message) bool {
		return m.GetWatching().GetGameId() == "echo" && m.GetWatching().GetFilesMonitored() == 0
	})
	f.verifyLinked(t)
	write(t, f.save, []byte("slot\nfirst"))
	f.confirm(t, c, "slot\nfirst")
	f.offline.Store(true)
	if resume != nil {
		resume()
	} else {
		c.CloseNow()
	}
	f.waitDelivery(t, false, 0)
	write(t, f.save, []byte("slot\noffline"))
	// Keep reconnect blocked until the watcher has observed the edit.
	f.waitDelivery(t, false, 1)
	f.offline.Store(false)
	c = f.connect(t, "1.0.0", dir)
	f.confirm(t, c, "slot\noffline")
	f.wait(t, "/logs", func(status int, b []byte) bool {
		if status != http.StatusOK || !f.cleanLogs(b) {
			t.Fatal("missing or unsafe diagnostic entries")
		}
		return true
	})
}

func (f *fixture) restarted(t *testing.T) {
	t.Helper()
	c := f.connect(t, "1.1.0", filepath.Dir(f.save))
	f.verifyLinked(t)
	f.confirm(t, c, "slot\noffline")
}

func (f *fixture) checkDownloads(t *testing.T) {
	t.Helper()
	if f.downloads.Load() != 1 {
		t.Fatalf("expected warm plugin reuse, got %d downloads", f.downloads.Load())
	}
}

// A successful local uninstall must also work when remote revocation fails.
// Reuse the signed release already served by the lifecycle fixture.
func (f *fixture) offlineMigration(t *testing.T) {
	t.Helper()
	legacy := filepath.Join(f.home, ".config", "savecraft", "env")
	write(
		t,
		legacy,
		[]byte("SAVECRAFT_SERVER_URL="+f.URL+"\nSAVECRAFT_AUTH_TOKEN="+token+"\nSAVECRAFT_SOURCE_UUID="+source+"\n"),
	)
	xdg := filepath.Join(f.home, "settings")
	target := filepath.Join(xdg, "savecraft", "env")
	f.env = append(f.env, "XDG_CONFIG_HOME="+xdg)
	// A customized, enabled login unit still consumes the original profile
	// when service migration refuses to replace it.
	unit := filepath.Join(f.home, ".config", "systemd", "user", "savecraft-daemon.service")
	wants := filepath.Join(filepath.Dir(unit), "default.target.wants", filepath.Base(unit))
	custom := []byte(
		"[Service]\nExecStart=\"" + f.bin + "\" run\nEnvironmentFile=%h/.config/savecraft/env\nRestart=no\n",
	)
	write(t, unit, custom)
	check(t, os.MkdirAll(filepath.Dir(wants), 0700))
	check(t, os.Symlink(unit, wants))
	original := read(t, legacy)
	tools := t.TempDir()
	stub := filepath.Join(tools, "systemctl")
	write(t, stub, []byte("#!/usr/bin/env bash\ntouch \"$HOME/manager-called\"\nexit 1\n"))
	check(t, os.Chmod(stub, 0700))
	cmd := exec.CommandContext(t.Context(), "bash", "install/install.sh")
	cmd.Env = append(slices.Clone(f.env), "PATH="+tools+":"+os.Getenv("PATH"))
	if output, err := cmd.CombinedOutput(); err == nil || !bytes.Contains(output, []byte("Failed to register daemon")) {
		t.Fatalf("expected service migration refusal: %v, %s", err, output)
	}
	if _, err := os.Stat(filepath.Join(f.home, "manager-called")); !os.IsNotExist(err) {
		t.Fatal("custom unit should be refused before contacting the service manager")
	}
	if !bytes.Equal(read(t, legacy), original) || !bytes.Equal(read(t, wants), custom) {
		t.Fatal("failed service migration changed active login credentials or unit")
	}
	// A manual retry cannot replace the active login unit either.
	f.install(t, "")
	if !bytes.Equal(read(t, legacy), original) {
		t.Fatal("manual reinstall stripped credentials from the enabled login profile")
	}
	check(t, os.Remove(wants))
	check(t, os.Remove(unit))
	f.install(t, "")
	migrated := string(read(t, target))
	if !strings.Contains(migrated, token) || !strings.Contains(migrated, source) {
		t.Fatal("legacy source was not migrated")
	}
	f.offline.Store(true)
	f.remove(t, xdg)
	f.install(t, "")
	reinstalled := string(read(t, target))
	if strings.Contains(reinstalled, token) || strings.Contains(reinstalled, source) {
		t.Fatal("reinstall reused removed credentials")
	}
}
