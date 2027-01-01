package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/osfs"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/runner"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate"
	"github.com/joshsymonds/savecraft-client/internal/signing"
	"github.com/joshsymonds/savecraft-client/internal/watcher"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

type subsystems struct {
	fsys    *osfs.OSFS
	watcher *watcher.FSWatcher
	runner  *runner.WazeroRunner
	plugins *pluginmgr.Manager
	updater *selfupdate.HTTPUpdater
}

func (s *subsystems) close(ctx context.Context, logger *slog.Logger) {
	if closeErr := s.runner.Close(ctx); closeErr != nil {
		logger.ErrorContext(ctx, "close runner", slog.Any("error", closeErr))
	}

	if closeErr := s.watcher.Close(); closeErr != nil {
		logger.ErrorContext(ctx, "close watcher", slog.Any("error", closeErr))
	}
}

// createSubsystems wires the daemon's subsystems. version is the compiled-in
// build version (ldflag main.version) — it is the anti-rollback floor for
// self-update and must NOT be the env-derived runtime version.
func createSubsystems(
	ctx context.Context, cfg *appConfig, appName, version string, logger *slog.Logger,
) (*subsystems, error) {
	fsys := osfs.New()

	wt, err := watcher.New()
	if err != nil {
		return nil, &commandError{"Could not create the save watcher. Check system file and watch limits.", err}
	}

	// Plugin and self-update signature verification is unconditional: there is
	// no env var, flag, or config that can disable it (epic R3).
	wr, err := runner.NewWazeroRunner(ctx, runner.WithVerifier(signing.PublicKey()))
	if err != nil {
		wt.Close()

		return nil, &commandError{
			"Could not initialize the plugin runner. Restart the daemon and check the installation.",
			err,
		}
	}

	pubKey := signing.PublicKey()

	cacheDir := pluginmgr.DefaultCacheDir(appName)
	cache := pluginmgr.NewCache(cacheDir)
	// Plugin manifest + binaries come from the server origin (the Worker that
	// serves them) as a CI-signed aggregate, verified against the embedded key
	// (not the Worker). selfupdate stays on the install origin — that's where
	// the daemon binary + its manifest are served.
	reg := pluginmgr.NewHTTPRegistry(cfg.ServerURL, signing.PublicKey())

	mgr := pluginmgr.NewManager(reg, cache, wr, pubKey, logger, pluginmgr.WithDaemonVersion(version))
	if cfg.PluginDir != "" {
		mgr.SetLocalDir(cfg.PluginDir)
	}

	updateCacheDir := filepath.Join(cacheDir, "updates")
	updater := selfupdate.New(cfg.InstallURL, pubKey, updateCacheDir, version)

	return &subsystems{
		fsys:    fsys,
		watcher: wt,
		runner:  wr,
		plugins: mgr,
		updater: updater,
	}, nil
}

func newDaemonSocket(cfg *appConfig, logger *slog.Logger) *wsconn.Client {
	return wsconn.New(cfg.ServerURL+"/ws/daemon", cfg.AuthToken, wsconn.WithLogger(logger))
}

// registerResult holds credentials returned by WS registration.
type registerResult struct {
	SourceUUID        string
	Token             string
	LinkCode          string
	LinkCodeExpiresAt string
}

// appConfig holds bootstrap configuration loaded from the environment.
type appConfig struct {
	ServerURL  string
	InstallURL string
	AuthToken  string `json:"-"`
	PluginDir  string
	Daemon     daemon.Config
}

// Fold ASCII DNS host case and the HTTPS default port. Preserve the scheme
// and everything after the authority, including escapes and delimiters.
func setupServerKey(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil {
		return raw
	}
	scheme, address, _ := strings.Cut(raw, "://")
	authority := parsed.Host
	suffix, ok := strings.CutPrefix(address, authority)
	if !ok || parsed.Hostname() == "" {
		return raw
	}
	if scheme == "https" && parsed.Port() == "443" {
		authority = strings.TrimSuffix(authority, ":443")
	}
	if !strings.HasPrefix(authority, "[") {
		for _, c := range authority {
			if c > 127 {
				return raw
			}
		}
		authority = strings.ToLower(authority)
	}
	return scheme + "://" + authority + suffix
}

// requireSecureURL rejects any server/install URL that is not TLS-protected.
// Plaintext http://ws:// is permitted ONLY when dev mode is explicitly set
// AND the host is loopback — so the dev escape can never be aimed at a remote
// plaintext MITM, and it is never reachable by mere absence of config
// (finding 4.2 / epic R7).
func requireSecureURL(rawURL string, devMode bool) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", rawURL, err)
	}
	if parsed.Host == "" {
		return fmt.Errorf("URL %q has no host", rawURL)
	}
	switch parsed.Scheme {
	case "https", "wss":
		return nil
	case "http", "ws":
		if !devMode {
			return fmt.Errorf("insecure URL %q: https:// (or wss://) required", rawURL)
		}
		host := parsed.Hostname()
		if host == "localhost" {
			return nil
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return nil
		}
		return fmt.Errorf(
			"insecure URL %q: plaintext is allowed only for a loopback host in dev mode", rawURL,
		)
	default:
		return fmt.Errorf("unsupported URL scheme in %q", rawURL)
	}
}

func loadConfig(serverURLDefault, installURLDefault, version string) (*appConfig, error) {
	serverURL := os.Getenv(envServerURL)
	if serverURL == "" {
		serverURL = serverURLDefault
	}
	if serverURL == "" {
		return nil, fmt.Errorf("SAVECRAFT_SERVER_URL is required")
	}

	installURL := os.Getenv("SAVECRAFT_INSTALL_URL")
	if installURL == "" {
		installURL = installURLDefault
	}
	if installURL == "" {
		return nil, fmt.Errorf("SAVECRAFT_INSTALL_URL is required")
	}

	// The server→daemon channel (config push, update URLs, watch dirs, the
	// bearer token) must be TLS-protected. Plaintext is loopback-only and
	// requires an explicit dev opt-in — never the absence of config.
	devMode := os.Getenv("SAVECRAFT_DEV") != ""
	if err := requireSecureURL(serverURL, devMode); err != nil {
		return nil, fmt.Errorf("SAVECRAFT_SERVER_URL: %w", err)
	}
	if err := requireSecureURL(installURL, devMode); err != nil {
		return nil, fmt.Errorf("SAVECRAFT_INSTALL_URL: %w", err)
	}

	authToken := os.Getenv(envAuthToken)

	sourceID := os.Getenv("SAVECRAFT_SOURCE_ID")
	if sourceID == "" {
		hostname, err := os.Hostname()
		if err != nil {
			return nil, fmt.Errorf("get hostname for source ID: %w", err)
		}

		sourceID = hostname
	}

	pluginDir := os.Getenv("SAVECRAFT_PLUGIN_DIR")

	sourceUUID := os.Getenv("SAVECRAFT_SOURCE_UUID")

	return &appConfig{
		ServerURL:  serverURL,
		InstallURL: installURL,
		AuthToken:  authToken,
		PluginDir:  pluginDir,
		Daemon: daemon.Config{
			ServerURL:  serverURL,
			AuthToken:  authToken,
			SourceID:   sourceID,
			SourceUUID: sourceUUID,
			Version:    version,
			Games:      make(map[string]daemon.GameConfig),
		},
	}, nil
}

// daemonConfigDefaults creates a daemon.Config with minimal defaults.
func daemonConfigDefaults(sourceID, version string) daemon.Config {
	return daemon.Config{
		SourceID: sourceID,
		Version:  version,
		Games:    make(map[string]daemon.GameConfig),
	}
}

// autoRegister checks if the daemon has credentials. If not, it connects to
// /ws/register and sends a Register proto to create a new source. Persists
// credentials to the env file and updates config in place. Returns
// (result, true, nil) if registration happened, or (nil, false, nil) if
// credentials already exist.
func autoRegister(ctx context.Context, cfg *appConfig, envPath string) (*registerResult, bool, error) {
	if cfg.AuthToken != "" {
		return nil, false, nil
	}

	return registerOnLogin(ctx, cfg, envPath, runtime.GOOS == osWindows, wsRegister)
}

func registerOnLogin(
	ctx context.Context, cfg *appConfig, envPath string, windowsLogin bool,
	register func(context.Context, string, string) (*registerResult, error),
) (*registerResult, bool, error) {
	var generation string
	if windowsLogin {
		// Compete with setup before creating a remote source. A login
		// that already loaded credentials needs no lock to become ready.
		lock, err := lockSetup(envPath)
		if err != nil {
			return nil, false, err
		}
		defer lock.Close()
		if _, err := currentRegistration(envPath, nil); err != nil {
			return nil, false, err
		}
		generation = rand.Text()
	}
	result, err := register(ctx, cfg.ServerURL, cfg.Daemon.SourceID)
	if err != nil {
		return nil, false, &commandError{registrationAdvice, err}
	}

	// Persist credentials.
	var writeErr error
	if generation != "" {
		writeErr = saveRegistrationLocked(envPath, cfg.ServerURL, result, envfile.Write, nil, generation)
	} else {
		writeErr = persistRegistration(envPath, cfg.ServerURL, result, envfile.Write)
	}
	if writeErr != nil {
		return nil, false, &commandError{persistAdvice, writeErr}
	}

	if generation != "" {
		if err := os.Setenv(envGeneration, generation); err != nil {
			return nil, false, fmt.Errorf("set registration ID: %w", err)
		}
	}

	// Update config in place.
	cfg.AuthToken = result.Token
	cfg.Daemon.AuthToken = result.Token
	cfg.Daemon.SourceUUID = result.SourceUUID

	return result, true, nil
}

const (
	envUUID       = "SAVECRAFT_SOURCE_UUID"
	envGeneration = "SAVECRAFT_REGISTRATION_ID"
)

// Merge only the credential fields. Refuse partial registration responses
// before touching either the existing file or the running configuration.
func persistRegistration(
	path, serverURL string,
	result *registerResult,
	write func(string, map[string]string) error,
) error {
	return saveRegistration(path, serverURL, result, write, nil, "")
}

func (result *registerResult) complete() bool {
	return result != nil && strings.TrimSpace(result.Token) != "" && strings.TrimSpace(result.SourceUUID) != ""
}

func saveRegistration(
	path, serverURL string,
	result *registerResult,
	write func(string, map[string]string) error,
	saved map[string]string,
	generation string,
) error {
	if !result.complete() {
		return fmt.Errorf("incomplete registration credentials")
	}
	lock, err := envfile.LockRegistration(path)
	if err != nil {
		return fmt.Errorf("protect credential update: %w", err)
	}
	defer lock.Close()
	return saveRegistrationLocked(path, serverURL, result, write, saved, generation)
}

func currentRegistration(path string, saved map[string]string) (map[string]string, error) {
	vars, err := envfile.Read(path)
	if err != nil {
		return nil, fmt.Errorf("read previous configuration: %w", err)
	}
	// Verification and registration may have taken several network round trips.
	for _, key := range []string{envAuthToken, envUUID, envServerURL, envGeneration} {
		if (saved != nil || key == envAuthToken) && vars[key] != saved[key] {
			return nil, fmt.Errorf("credentials changed during registration, rerun setup")
		}
	}
	return vars, nil
}

func saveRegistrationLocked(
	path, serverURL string,
	result *registerResult,
	write func(string, map[string]string) error,
	saved map[string]string,
	generation string,
) error {
	if !result.complete() {
		return fmt.Errorf("incomplete registration credentials")
	}
	vars, err := currentRegistration(path, saved)
	if err != nil {
		return err
	}
	if generation != "" {
		vars[envGeneration] = generation
	}
	vars[envAuthToken] = result.Token
	vars["SAVECRAFT_SOURCE_UUID"] = result.SourceUUID
	vars[envServerURL] = serverURL
	return write(path, vars)
}

// wsRegister connects to /ws/register and performs source registration over
// WebSocket + protobuf.
func wsRegister(ctx context.Context, serverURL, hostname string) (*registerResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	wsURL := strings.Replace(serverURL, "http://", "ws://", 1)
	wsURL = strings.Replace(wsURL, "https://", "wss://", 1)
	wsURL += "/ws/register"

	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{},
	})
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", wsURL, err)
	}
	defer conn.CloseNow()

	// Send Register message.
	registerMsg := &pb.Message{Payload: &pb.Message_Register{Register: &pb.Register{
		Hostname: hostname,
		Os:       runtime.GOOS,
		Arch:     runtime.GOARCH,
		Device:   daemon.DetectDevice(),
	}}}
	data, marshalErr := proto.Marshal(registerMsg)
	if marshalErr != nil {
		return nil, fmt.Errorf("marshal register: %w", marshalErr)
	}
	if writeErr := conn.Write(ctx, websocket.MessageBinary, data); writeErr != nil {
		return nil, fmt.Errorf("send register: %w", writeErr)
	}

	// Read RegisterResult response.
	_, respData, readErr := conn.Read(ctx)
	if readErr != nil {
		return nil, fmt.Errorf("read register result: %w", readErr)
	}

	var respMsg pb.Message
	if unmarshalErr := proto.Unmarshal(respData, &respMsg); unmarshalErr != nil {
		return nil, fmt.Errorf("unmarshal register result: %w", unmarshalErr)
	}

	rr, ok := respMsg.Payload.(*pb.Message_RegisterResult)
	if !ok {
		return nil, fmt.Errorf("unexpected response type: %T", respMsg.Payload)
	}

	result := rr.RegisterResult
	expiresAt := ""
	if result.LinkCodeExpiresAt != nil {
		expiresAt = result.LinkCodeExpiresAt.AsTime().Format("2006-01-02T15:04:05Z")
	}

	conn.Close(websocket.StatusNormalClosure, "registered")

	return &registerResult{
		SourceUUID:        result.SourceUuid,
		Token:             result.SourceToken,
		LinkCode:          result.LinkCode,
		LinkCodeExpiresAt: expiresAt,
	}, nil
}

// loadEnvFileDefaults reads the env file and sets environment variables
// for any keys not already set. Auto-registration writes credentials here
// on first boot; subsequent runs pick them up automatically.
func loadEnvFileDefaults(appName string) error {
	return loadEnvFileDefaultsFromPath(envfile.EnvFilePath(appName))
}

func loadEnvFileDefaultsFromPath(path string) error {
	return loadDaemonEnvironment(path, false)
}

func loadDaemonEnvironment(path string, windowsLogin bool) error {
	if err := envfile.Secure(path); err != nil {
		return fmt.Errorf("secure environment: %w", err)
	}
	vars, err := envfile.Read(path)
	if err != nil {
		return fmt.Errorf("read environment: %w", err)
	}
	// A supervisor or update child may inherit an older profile. Keep
	// the generation, credentials and their origin from one snapshot.
	if windowsLogin && vars[envAuthToken] != "" && vars[envGeneration] != "" {
		for _, key := range []string{envGeneration, envAuthToken, envUUID, envServerURL} {
			if err := os.Setenv(key, vars[key]); err != nil {
				return fmt.Errorf("load saved identity: %w", err)
			}
		}
	}
	for key, value := range vars {
		if os.Getenv(key) == "" {
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("load configuration: %w", err)
			}
		}
	}
	return nil
}
