package cmd

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

// setupDeps holds injectable dependencies for the setup command.
// Tests replace these with fakes; production uses real implementations.
type setupDeps struct {
	installService func() error
	verifyToken    func(ctx context.Context, serverURL, token string) error
	register       func(ctx context.Context, serverURL, hostname string) (*registerResult, error)
	writeEnv       func(path string, vars map[string]string) error
	startDaemon    func(context.Context, *registerResult, string) error
	startTray      func(trayPath string, args ...string) error
	boot           func(ctx context.Context) (*localapi.BootResponse, error)
	link           func(ctx context.Context) (*localapi.LinkResponse, int, error)
	sleep          func(d time.Duration)
}

// setupConfig holds resolved configuration for the setup command.
type setupConfig struct {
	profileLocked bool
	registration  *registerResult
	defaultOrigin string
	generation    string
	serverURL     string
	statusPort    string
	version       string
	envPath       string
	authToken     string // from env file, may be empty
	hostname      string
	trayPath      string // empty if tray binary not found
	output        io.Writer
}

// setupPollSchedule returns the backoff intervals for polling the daemon local API.
// Total: ~26.5s (500ms + 1s + 1s + 12×2s).
func setupPollSchedule() []time.Duration {
	return []time.Duration{
		500 * time.Millisecond,
		time.Second, time.Second,
		2 * time.Second, 2 * time.Second, 2 * time.Second,
		2 * time.Second, 2 * time.Second, 2 * time.Second,
		2 * time.Second, 2 * time.Second, 2 * time.Second,
		2 * time.Second, 2 * time.Second, 2 * time.Second,
	}
}

func buildSetupCommand(serverURL, appName, statusPort, version string) *cobra.Command {
	return buildSetupWithDeps(serverURL, appName, statusPort, version, defaultSetupDeps)
}

func defaultSetupDeps(appName string, client *localapi.Client) setupDeps {
	svcCfg := svcmgr.Config{
		Name:        appName + "-daemon",
		DisplayName: serviceDisplayName,
		Description: serviceDescription,
		AppName:     appName,
	}

	return setupDeps{
		installService: func() error { return svcmgr.Control(svcCfg, "install") },
		verifyToken:    httpVerifyToken,
		register:       wsRegister,
		writeEnv:       envfile.Write,
		startDaemon: func(ctx context.Context, reg *registerResult, generation string) error {
			return startSetupDaemon(ctx, svcCfg, client, reg, generation)
		},
		startTray: func(path string, args ...string) error {
			return startTrayProcess(envfile.EnvFilePath(appName), path, args...)
		},
		boot:  client.Boot,
		link:  client.Link,
		sleep: time.Sleep,
	}
}

func buildSetupWithDeps(
	serverURL, appName, statusPort, version string,
	makeDeps func(string, *localapi.Client) setupDeps,
) *cobra.Command {
	command := &cobra.Command{
		Use:   "setup",
		Short: "Install, register, and start the daemon (idempotent)",
		Long: `Performs the full post-download installation lifecycle:

1. Registers autostart (OS service / registry)
2. Validates existing credentials or registers a new source
3. Starts the daemon and tray app
4. Waits for link code and displays it

Safe to run multiple times — reuses valid credentials and recovers
from stale state automatically.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := loadEnvFileDefaults(appName); err != nil {
				return fmt.Errorf("load env: %w", err)
			}
			port, err := envfile.StatusPort(appName, statusPort)
			if err != nil {
				return fmt.Errorf("read status port: %w", err)
			}

			resolvedServerURL := os.Getenv(envServerURL)
			if resolvedServerURL == "" {
				resolvedServerURL = serverURL
			}

			if err := requireSecureURL(resolvedServerURL, os.Getenv("SAVECRAFT_DEV") != ""); err != nil {
				return err
			}

			hostname, err := os.Hostname()
			if err != nil {
				return &commandError{"Could not read the device name. Check system settings.", err}
			}
			if envID := os.Getenv("SAVECRAFT_SOURCE_ID"); envID != "" {
				hostname = envID
			}

			exePath, exeErr := os.Executable()
			if exeErr != nil {
				return &commandError{"Could not locate the daemon executable. Check the installation.", exeErr}
			}

			trayPath := filepath.Join(filepath.Dir(exePath), "savecraft-tray"+trayBinaryExt())
			if _, statErr := os.Stat(trayPath); statErr != nil {
				trayPath = ""
			}

			client, err := localapi.NewProfileClient("http://localhost:"+port, appName)
			if err != nil {
				return &commandError{"Could not identify the current user. Check the Savecraft profile.", err}
			}
			cfg := setupConfig{
				profileLocked: runtime.GOOS == osWindows,
				defaultOrigin: serverURL,

				serverURL:  resolvedServerURL,
				statusPort: port,
				version:    version,
				envPath:    envfile.EnvFilePath(appName),
				authToken:  os.Getenv(envAuthToken),
				hostname:   hostname,
				trayPath:   trayPath,
				output:     cmd.OutOrStdout(),
			}

			deps := makeDeps(appName, client)
			return runSetup(cmd.Context(), cfg, deps)
		},
	}
	if runtime.GOOS == osWindows {
		serializeSetup(command, envfile.EnvFilePath(appName))
	}
	return command
}

// Hold the profile from the first read through readiness. A second
// setup must not register or retire this setup's daemon.
func serializeSetup(command *cobra.Command, path string) {
	run := command.RunE
	command.RunE = func(cmd *cobra.Command, args []string) error {
		lock, err := lockSetup(path)
		if err != nil {
			return err
		}
		defer lock.Close()
		return run(cmd, args)
	}
}

func lockSetup(path string) (*os.File, error) {
	lock, err := envfile.LockRegistration(path)
	if err != nil {
		const advice = "Wait for registration to finish, check profile permissions and retry setup."
		return nil, &commandError{advice, err}
	}
	return lock, nil
}

func runSetup(ctx context.Context, cfg setupConfig, deps setupDeps) error {
	output := cfg.output

	// Step 1: Register autostart.
	fmt.Fprint(output, "  [1/4] Registering autostart...")
	if err := deps.installService(); err != nil {
		fmt.Fprintln(output)

		return &commandError{"Could not register autostart. Check service permissions.", err}
	}
	fmt.Fprintln(output, " done")

	// Step 2: Credential check + registration.
	if err := setupCredentials(ctx, &cfg, deps, output); err != nil {
		return err
	}

	// Step 3: Start daemon + tray.
	fmt.Fprint(output, "  [3/4] Starting daemon...")
	if err := deps.startDaemon(ctx, cfg.registration, cfg.generation); err != nil {
		fmt.Fprintln(output)

		if failure, ok := errors.AsType[*commandError](err); ok {
			return failure
		}
		return &commandError{"Could not start daemon. Check the service installation.", err}
	}
	if cfg.trayPath != "" {
		if trayErr := deps.startTray(cfg.trayPath); trayErr != nil {
			return fmt.Errorf("start tray: %w", trayErr)
		}
	}
	fmt.Fprintln(output, " done")

	// Step 4: Wait for link code.
	return setupPollLink(ctx, cfg, deps, output)
}

var errTokenRejected = errors.New("token rejected (HTTP 401)")

func setupCredentials(ctx context.Context, cfg *setupConfig, deps setupDeps, output io.Writer) error {
	saved, err := envfile.Read(cfg.envPath)
	if err != nil {
		return fmt.Errorf("read saved credentials: %w", err)
	}
	cfg.generation = saved[envGeneration]
	if err := cfg.checkOverrides(saved); err != nil {
		return err
	}
	fmt.Fprint(output, "  [2/4] Checking credentials...")
	if cfg.authToken != "" {
		verifyCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := deps.verifyToken(verifyCtx, cfg.serverURL, cfg.authToken)
		cancel()
		if cfg.profileLocked {
			if _, checkErr := currentRegistration(cfg.envPath, saved); checkErr != nil {
				return &commandError{"Credentials changed. Run setup again.", checkErr}
			}
		}
		switch {
		case err == nil:
			fmt.Fprintln(output, " valid")
			return nil
		case !errors.Is(err, errTokenRejected):
			fmt.Fprintln(output, " verification unavailable, keeping existing credentials for reconnect")
			return nil
		default:
			fmt.Fprintln(output, " verification failed, re-registering")
		}
	} else {
		fmt.Fprintln(output, " none found, registering")
	}
	result, err := deps.register(ctx, cfg.serverURL, cfg.hostname)
	if err != nil {
		return &commandError{registrationAdvice, err}
	}
	cfg.generation = rand.Text()
	save := saveRegistration
	if cfg.profileLocked {
		save = saveRegistrationLocked
	}
	if err := save(cfg.envPath, cfg.serverURL, result, deps.writeEnv, saved, cfg.generation); err != nil {
		return &commandError{persistAdvice, err}
	}
	fmt.Fprintln(output, "  [2/4] Registered")
	cfg.registration = result
	return nil
}

func (cfg setupConfig) checkOverrides(saved map[string]string) error {
	if saved[envAuthToken] != "" {
		origin := saved[envServerURL]
		if origin == "" {
			origin = cfg.defaultOrigin
		}
		if saved[envAuthToken] != cfg.authToken ||
			(origin != "" && setupServerKey(origin) != setupServerKey(cfg.serverURL)) ||
			(saved[envUUID] != "" && os.Getenv(envUUID) != "" && saved[envUUID] != os.Getenv(envUUID)) {
			return errors.New(
				"saved credentials conflict with environment overrides, clear SAVECRAFT_AUTH_TOKEN, SAVECRAFT_SOURCE_UUID and SAVECRAFT_SERVER_URL before setup",
			)
		}
	}
	return nil
}

func (cfg setupConfig) ready(boot *localapi.BootResponse) bool {
	return (cfg.version == "" || boot.Version == cfg.version) &&
		(cfg.generation == "" || cfg.generation == boot.Generation) &&
		(boot.State == localapi.StateRunning || boot.State == localapi.StateRegistered)
}

func setupPollLink(parent context.Context, cfg setupConfig, deps setupDeps, output io.Writer) error {
	fmt.Fprintln(output, "  [4/4] Waiting for daemon...")
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	ready := false
	for _, delay := range setupPollSchedule() {
		deps.sleep(delay)
		if ctx.Err() != nil {
			break
		}
		boot, err := deps.boot(ctx)
		if err != nil && ctx.Err() != nil {
			break
		}
		ready = false
		if err != nil {
			continue
		}
		if boot.State == localapi.StateError {
			return &commandError{"daemon startup failed, check configuration and connectivity.", nil}
		}
		if !cfg.ready(boot) {
			continue
		}
		ready = true
		if boot.Linked {
			fmt.Fprintln(output, "  Already linked to your account.")
			return nil
		}
		link, status, err := deps.link(ctx)
		if err != nil {
			ready = ctx.Err() != nil
			continue
		}
		if status == http.StatusOK && link != nil && link.ValidAt(time.Now()) {
			printLinkCode(output, link.LinkCode, link.LinkURL)
			return nil
		}
	}
	return setupPollResult(parent.Err(), ready, output)
}

// An exhausted local polling budget preserves a confirmed ready sample.
// Cancellation by the caller always wins.
func setupPollResult(canceled error, ready bool, output io.Writer) error {
	if canceled != nil {
		return &commandError{"Setup stopped. Run setup again to finish.", canceled}
	}
	if ready {
		fmt.Fprintln(
			output,
			"  Daemon ready. Account confirmation pending. Check your connection and open the tray to finish pairing.",
		)
		return nil
	}
	return &commandError{"daemon not ready after startup. Check the local port and restart Savecraft.", nil}
}

func printLinkCode(output io.Writer, code, linkURL string) {
	fmt.Fprintln(output)
	fmt.Fprintln(output, "  =============================")
	fmt.Fprintf(output, "  Link code: %s\n", code)
	fmt.Fprintln(output, "  =============================")
	fmt.Fprintln(output)
	fmt.Fprintf(output, "  Visit %s to connect this device.\n", linkURL)
}

// httpVerifyToken checks whether a source token is still valid by hitting
// the server's /api/v1/verify endpoint.
func httpVerifyToken(ctx context.Context, serverURL, token string) error {
	verifyURL := strings.TrimRight(serverURL, "/") + "/api/v1/verify"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, verifyURL, nil)
	if err != nil {
		return fmt.Errorf("create verify request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)

	// Only the configured verification endpoint can reject these credentials.
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("verify request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return errTokenRejected
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token rejected (HTTP %d)", resp.StatusCode)
	}

	return nil
}

// startTrayProcess launches the tray app as a background process.
// Extra args (e.g. --link-code, --link-url) are passed through.
func startTrayProcess(envPath, path string, args ...string) error {
	trayCmd := exec.CommandContext(
		context.Background(), path, args...,
	)
	env, err := envfile.ChildEnvironment(envPath)
	if err != nil {
		return fmt.Errorf("prepare tray environment: %w", err)
	}
	trayCmd.Env = env
	if err := trayCmd.Start(); err != nil {
		return fmt.Errorf("start tray: %w", err)
	}

	_ = trayCmd.Process.Release()

	return nil
}
