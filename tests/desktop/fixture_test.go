package desktop_test

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/signing"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path string, b []byte) {
	t.Helper()
	check(t, os.MkdirAll(filepath.Dir(path), 0700))
	check(t, os.WriteFile(path, b, 0600))
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	check(t, err)
	return data
}

func run(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", cmd, err, output)
	}
}

type fixture struct {
	*peer
	artifacts, home, bin, overlay, api, save string
	env                                      []string
	key                                      ed25519.PrivateKey
	guest                                    string
}

func (f *fixture) publish(t *testing.T, path string, b []byte) {
	t.Helper()
	dest := filepath.Join(f.artifacts, path)
	write(t, dest, b)
	write(t, dest+".sig", signing.Sign(f.key, b))
}

func prepare(t *testing.T, guest string) *fixture {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "profile with spaces")
	artifacts := filepath.Join(root, "artifacts")
	p := newPeer(t, artifacts)
	pub, key, err := signing.GenerateKeypair()
	check(t, err)
	if guest != "" {
		home = os.Getenv("HOME")
		key = ed25519.NewKeyFromSeed(read(t, filepath.Join(guest, "seed")))
		pub = key.Public().(ed25519.PublicKey)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	check(t, err)
	ca := filepath.Join(root, "ca.pem")
	write(t, ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.Certificate().Raw}))

	// Add trust anchors only to this test build. Windows doesn't use SSL_CERT_FILE.
	extra := filepath.Join(root, "fixture.go")
	write(t, extra, fmt.Appendf(nil, `package signing

import ("crypto/x509"; "os")

func init() {
 if err:=os.Setenv("GODEBUG","x509usefallbackroots=1"); err!=nil {panic(err)}
 embeddedPublicKey = []byte(%q)
 roots := x509.NewCertPool()
 if !roots.AppendCertsFromPEM([]byte(%q)) { panic("invalid fixture certificate") }
 x509.SetFallbackRoots(roots)
}
`, pub, read(t, ca)))
	overlay := filepath.Join(root, "overlay.json")
	overlayData, err := json.Marshal(map[string]any{"Replace": map[string]string{"internal/signing/fixture.go": extra}})
	check(t, err)
	write(t, overlay, overlayData)
	listener, err := net.Listen("tcp", "localhost:0")
	check(t, err)
	_, port, err := net.SplitHostPort(listener.Addr().String())
	check(t, err)
	check(t, listener.Close())

	bin := filepath.Join(home, ".local", "bin", "savecraft-daemon")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	f := &fixture{
		peer:      p,
		guest:     guest,
		artifacts: artifacts,
		home:      home,
		key:       key,
		overlay:   overlay,
		bin:       bin,
		api:       "http://localhost:" + port,
		save:      filepath.Join(home, "Synthetic Games", "slot.sav"),
	}
	check(t, os.MkdirAll(filepath.Dir(f.save), 0700))
	// No host account, proxy, session bus, credentials or application settings.
	f.env = []string{"HOME=" + home, "USERPROFILE=" + home, "APPDATA=" + filepath.Join(home, "Roaming"),
		"LOCALAPPDATA=" + filepath.Join(home, "Local"), "TMPDIR=" + root, "TEMP=" + root, "TMP=" + root,
		"PATH=" + os.Getenv("PATH"), "GODEBUG=x509usefallbackroots=1", "CURL_CA_BUNDLE=" + ca, "SSL_CERT_FILE=" + ca,
		"SAVECRAFT_INSTALL_URL=" + p.URL, "SAVECRAFT_SERVER_URL=" + p.URL, "SAVECRAFT_INSTALLER_VERSION=1.0.0",
		"SAVECRAFT_ED25519_PUBKEY=" + base64.StdEncoding.EncodeToString(der), "SAVECRAFT_STATUS_PORT=" + port,
		"SAVECRAFT_CACHE_DIR=" + filepath.Join(home, "shared", "plugins")}
	if runtime.GOOS == "windows" {
		f.env = append(f.env, "SystemRoot="+os.Getenv("SystemRoot"))
	}

	wasmPath := filepath.Join(guest, "echo.wasm")
	if guest != "" {
		f.env = append(f.env, "XDG_CONFIG_HOME="+os.Getenv("XDG_CONFIG_HOME"), "XDG_RUNTIME_DIR="+os.Getenv("XDG_RUNTIME_DIR"), "USER=deck")
	} else {
		wasmPath = filepath.Join(root, "echo.wasm")
		build := exec.CommandContext(t.Context(), "go", "build", "-o", wasmPath, "./plugins/echo")
		build.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
		run(t, build)
	}
	wasm := read(t, wasmPath)
	f.publish(t, "plugins/echo.wasm", wasm)
	info := pluginmgr.PluginInfo{
		GameID:         "echo",
		Name:           "Echo",
		Version:        "1.0.0",
		FileExtensions: []string{".sav"},
		SHA256:         fmt.Sprintf("%x", sha256.Sum256(wasm)),
		URL:            p.URL + "/plugins/echo.wasm",
	}
	manifest, err := json.Marshal(map[string]any{"plugins": map[string]any{"echo": info}})
	check(t, err)
	f.publish(t, "plugins/manifest.json", manifest)
	return f
}

func (f *fixture) buildDaemon(t *testing.T, version, path string) {
	t.Helper()
	flags := "-s -w -X main.version=" + version + " -X main.serverURLDefault=" + f.URL + " -X main.installURLDefault=" + f.URL + " -X main.frontendURLDefault=" + f.URL
	if runtime.GOOS == "windows" {
		flags += " -H=windowsgui -X main.appName=savecraft -X main.statusPortDefault=" + strings.TrimPrefix(f.api, "http://localhost:")
	}
	build := exec.CommandContext(
		t.Context(),
		"go",
		"build",
		"-overlay",
		f.overlay,
		"-ldflags",
		flags,
		"-o",
		path,
		"./cmd/savecraftd",
	)
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	run(t, build)
}

func (f *fixture) install(t *testing.T, version string) {
	t.Helper()
	if version != "" {
		path := filepath.Join(f.guest, version)
		if f.guest == "" {
			path = filepath.Join(t.TempDir(), filepath.Base(f.bin))
			f.buildDaemon(t, version, path)
		}
		data := read(t, path)
		if runtime.GOOS == "windows" {
			write(t, f.bin, data)
			return
		}
		arch := runtime.GOOS + "-" + runtime.GOARCH
		f.publish(t, "daemon/savecraft-daemon-"+arch, data)
		f.publish(
			t,
			"daemon/manifest.json",
			fmt.Appendf(nil, `{"%s":{"version":"%s","sha256":"%x"}}`, arch, version, sha256.Sum256(data)),
		)
	}
	if runtime.GOOS == "linux" {
		cmd := exec.CommandContext(t.Context(), "bash", "install/install.sh", "--no-service")
		if f.guest != "" {
			cmd = exec.CommandContext(t.Context(), "bash", filepath.Join(f.guest, "install.sh"))
		}
		cmd.Env = f.env
		run(t, cmd)
	}
}
