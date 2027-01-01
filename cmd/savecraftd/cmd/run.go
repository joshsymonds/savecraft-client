package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
	"github.com/joshsymonds/savecraft-client/internal/envfile"
	"github.com/joshsymonds/savecraft-client/internal/localapi"
	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	"github.com/joshsymonds/savecraft-client/internal/power"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate"
	"github.com/joshsymonds/savecraft-client/internal/selfupdate/handoff"
	"github.com/joshsymonds/savecraft-client/internal/svcmgr"
)

const osWindows = "windows"

func buildRunFunc(
	version, serverURLDefault, installURLDefault, appName, statusPortDefault, frontendURL string,
) func(cmd *cobra.Command, args []string) error {
	return func(_ *cobra.Command, _ []string) error {
		health := daemon.NewProcessHealth()
		replacement, err := handoff.Await()
		if err != nil {
			return fmt.Errorf("await handoff: %w", err)
		}
		binary, err := os.Executable()
		if err != nil {
			return fmt.Errorf("get executable path: %w", err)
		}
		staged := replacement && selfupdate.StartupPath(binary) != binary
		var inherited *os.File
		var recovery daemon.UpdateRecovery
		if replacement {
			binary = selfupdate.StartupPath(binary)
			inherited = selfupdate.InheritLifetime()
			if inherited != nil {
				defer inherited.Close()
			}
			recovery.TrayVersion = selfupdate.TakeTrayRetry()
		}
		// Hold the instance across shutdown, publication and any recovery.
		return selfupdate.WithInstance(appName, replacement, func() error {
			var failure error
			for {
				life := &updateLifecycle{
					health:      health,
					staged:      staged && replacement,
					binary:      binary,
					replacement: replacement,
					failure:     failure,
					recovery:    recovery,
				}
				life.restart.Inherited = inherited
				runErr := life.runDaemon(
					version,
					serverURLDefault,
					installURLDefault,
					appName,
					statusPortDefault,
					frontendURL,
				)
				recoverDaemon, restartErr := life.restart.Finish()
				if !recoverDaemon {
					return errors.Join(runErr, restartErr)
				}
				// The working image and instance are still ours.
				failure = restartErr
				recovery = life.recovery
				replacement = false
			}
		})
	}
}

type updateLifecycle struct {
	health      *daemon.ProcessHealth
	staged      bool
	binary      string
	replacement bool
	failure     error
	recovery    daemon.UpdateRecovery
	restart     selfupdate.Restart
	stop        func()
}

func (life *updateLifecycle) runDaemon(
	version, serverURLDefault, installURLDefault, appName, statusPortDefault, frontendURL string,
) error {
	ringBuf := localapi.NewDaemonRingBuffer(
		localapi.DefaultBufferSize,
		slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}), version,
	)
	logger := slog.New(ringBuf)
	slog.SetDefault(logger)

	svcCfg := svcmgr.Config{
		Name:        appName + "-daemon",
		DisplayName: serviceDisplayName,
		Description: serviceDescription,
		AppName:     appName,
	}

	runErr := svcmgr.Run(func(ctx context.Context) error {
		// A service or API stop cancels standby and vetoes publication.
		// An accepted restart stops only the old event loop.
		service, shutdown := context.WithCancel(ctx)
		defer shutdown()
		loop, restart := context.WithCancel(service)
		defer restart()
		life.stop = restart
		err := life.runDaemonLoop(
			loop, logger, ringBuf, shutdown, svcCfg,
			version, serverURLDefault, installURLDefault, appName, statusPortDefault, frontendURL,
		)
		if service.Err() != nil {
			life.restart.Cancel()
		}
		return err
	})
	if runErr != nil {
		return fmt.Errorf("daemon run: %w", runErr)
	}

	return nil
}

func (life *updateLifecycle) runDaemonLoop(
	ctx context.Context,
	logger *slog.Logger,
	ringBuf *localapi.RingBuffer,
	shutdownFn func(),
	svcCfg svcmgr.Config,
	version, serverURLDefault, installURLDefault, appName, statusPortDefault, frontendURL string,
) error {
	if err := loadDaemonEnvironment(envfile.EnvFilePath(appName), runtime.GOOS == osWindows); err != nil {
		return fmt.Errorf("load env: %w", err)
	}

	api, err := startLocalAPI(statusPortDefault, svcCfg, ringBuf, shutdownFn, logger, version)
	if err != nil {
		return err
	}
	defer func() {
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		if shutdownErr := api.Shutdown(shutCtx); shutdownErr != nil {
			logger.ErrorContext(shutCtx, "local API server shutdown failed", slog.Any("error", shutdownErr))
		}
	}()

	cfg, err := loadConfig(serverURLDefault, installURLDefault, version)
	if err != nil {
		api.SetError("configuration failed")
		logger.ErrorContext(ctx, "configuration failed")

		return &commandError{"Daemon configuration failed. Check server and install URL settings.", err}
	}

	// Register if no credentials exist. The daemon connects WS immediately
	// after registration — linking happens asynchronously over the WS connection.
	api.SetState(localapi.StateRegistering)
	envPath := envfile.EnvFilePath(appName)
	regResult, registered, regErr := autoRegister(ctx, cfg, envPath)
	if regErr != nil {
		const registrationFailure = "registration failed"
		const credentialFailure = "credential storage failed"
		if e, ok := errors.AsType[*commandError](regErr); ok && e.advice == persistAdvice {
			api.SetError(credentialFailure)
			logger.ErrorContext(ctx, credentialFailure)
		} else {
			api.SetError(registrationFailure)
			logger.ErrorContext(ctx, registrationFailure)
		}

		return fmt.Errorf("auto-register: %w", regErr)
	}

	api.SetGeneration(os.Getenv(envGeneration))
	if !registered {
		regResult = takeSetupLink(cfg.Daemon.SourceUUID)
		registered = regResult != nil
	}
	return life.runDaemonSubsystems(
		ctx,
		cfg,
		svcCfg,
		version,
		appName,
		frontendURL,
		api,
		regResult,
		registered,
		logger,
		localPort(statusPortDefault),
		newDaemonSocket(cfg, logger),
	)
}

// startLocalAPI creates and starts the local API server.
func startLocalAPI(
	statusPortDefault string,
	svcCfg svcmgr.Config,
	ringBuf *localapi.RingBuffer,
	shutdownFn func(),
	logger *slog.Logger, version string,
) (*localapi.Server, error) {
	statusPort := localPort(statusPortDefault)

	api := localapi.NewServer("localhost:"+statusPort, logger)
	if err := api.BindProfile(svcCfg.AppName); err != nil {
		return nil, fmt.Errorf("bind profile: %w", err)
	}
	api.SetRingBuffer(ringBuf)
	api.SetShutdownFunc(shutdownFn)
	api.SetRestartFunc(func() error {
		return svcmgr.Control(svcCfg, "restart")
	})
	if err := api.Start(version); err != nil {
		return nil, fmt.Errorf("start local API: %w", err)
	}
	return api, nil
}

// trayBinaryExt returns the file extension for binaries on the current platform.
func trayBinaryExt() string {
	if runtime.GOOS == osWindows {
		return ".exe"
	}
	return ""
}

func localPort(fallback string) string {
	if port := os.Getenv("SAVECRAFT_STATUS_PORT"); port != "" {
		return port
	}
	return fallback
}

func buildRestartFunc(ctx context.Context, dmn *daemon.Daemon, plain func() error) func() error {
	return func() error {
		return dmn.RequestRestart(ctx, plain)
	}
}

// runDaemonSubsystems creates subsystems, wires up repair, and runs the daemon.
func (life *updateLifecycle) runDaemonSubsystems(
	ctx context.Context,
	cfg *appConfig,
	svcCfg svcmgr.Config,
	version, appName, frontendURL string,
	api *localapi.Server,
	regResult *registerResult,
	newlyRegistered bool,
	logger *slog.Logger,
	statusPort string,
	ws daemon.WSClient,
) error {
	cfg.Daemon.ConfigDir = envfile.ConfigDir(appName)
	cfg.Daemon.Health = life.health
	cfg.Daemon.BinaryPath = life.binary
	trayPath := filepath.Join(filepath.Dir(life.binary), "savecraft-tray"+trayBinaryExt())
	if _, err := os.Stat(trayPath); runtime.GOOS == osWindows || err == nil {
		cfg.Daemon.TrayBinaryPath = trayPath
	}

	subsystems, err := createSubsystems(ctx, cfg, appName, version, logger)
	if err != nil {
		return err
	}
	defer subsystems.close(ctx, logger)

	dmn := daemon.New(cfg.Daemon, subsystems.fsys, subsystems.watcher, subsystems.runner,
		ws, subsystems.plugins, subsystems.updater, logger)

	// Start plugin watcher for local dev auto-reload when SAVECRAFT_PLUGIN_DIR is set.
	if cfg.PluginDir != "" {
		reloadCh := make(chan string, 10)
		pw, pwErr := pluginmgr.NewPluginWatcher(cfg.PluginDir, func(gameID string) {
			select {
			case reloadCh <- gameID:
			default:
				logger.WarnContext(ctx, "plugin reload channel full, skipping", slog.String("game_id", gameID))
			}
		}, pluginmgr.WithWatcherLogger(logger))
		if pwErr != nil {
			logger.WarnContext(ctx, "failed to start plugin watcher", slog.Any("error", pwErr))
		} else {
			dmn.SetPluginReloadCh(reloadCh)
			defer func() {
				if closeErr := pw.Close(); closeErr != nil {
					logger.ErrorContext(ctx, "close plugin watcher", slog.Any("error", closeErr))
				}
			}()
			logger.InfoContext(ctx, "plugin watcher started", slog.String("plugin_dir", cfg.PluginDir))
		}
	}

	// Start power event monitor for sleep/wake detection.
	// On Windows, signals on resume so the daemon can force-reconnect its WebSocket.
	// On other platforms, returns a nil channel (no-op).
	powerCh, powerStop := power.Monitor(ctx)
	defer powerStop()
	dmn.SetPowerResumeCh(powerCh)

	subsystems.updater.SetRestart(&life.restart)
	subsystems.updater.SetTrayTarget(cfg.Daemon.TrayBinaryPath, selfupdate.RestartTray)
	life.wireRestart(ctx, dmn, api, svcCfg, statusPort)

	dmn.SetLinkCallbacks(daemon.LinkCallbacks{
		OnReady: func() {
			if !life.replacement {
				api.Handle("/status", daemon.StatusHandler(dmn))
			}
			wireRepairCallback(dmn, frontendURL, api)
			api.SetUpdatePluginsFunc(dmn.UpdatePlugins)
			api.SetUpdateStatusFunc(dmn.UpdateStatus)
			api.SetDeliveryStatusFunc(dmn.DeliveryTitle)

			if newlyRegistered && regResult != nil {
				applyRegistration(ctx, cfg, dmn, api, regResult, frontendURL, logger)
				return
			}
			api.SetState(localapi.StateRunning)
		},
		OnLinked:  api.SetLinked,
		OnPending: func() { api.SetState(localapi.StateRunning) },
		OnLinkCode: func(code string, expiresAt time.Time) {
			linkURL := localapi.BuildLinkURL(frontendURL, code)
			api.SetRegistered(code, linkURL, expiresAt.Format(time.RFC3339))
		},
	})

	logger.InfoContext(ctx, "starting daemon")

	if runErr := dmn.Run(ctx); runErr != nil {
		return fmt.Errorf("daemon run: %w", runErr)
	}

	return nil
}

// applyRegistration configures the daemon and local API after a fresh registration,
// and launches the tray app. The MSI cannot launch the tray directly because
// InstallExecuteSequence custom actions run inside the msiexec service context
// without access to the user's interactive desktop (Shell_NotifyIcon fails).
// The daemon runs fine headless from that context and spawns the tray here.
// On subsequent logins, both processes start from their HKCU Run keys.
func applyRegistration(
	ctx context.Context,
	cfg *appConfig,
	dmn *daemon.Daemon,
	api *localapi.Server,
	regResult *registerResult,
	frontendURL string,
	logger *slog.Logger,
) {
	linkExpiry, parseErr := time.Parse(time.RFC3339, regResult.LinkCodeExpiresAt)
	if parseErr != nil || !linkExpiry.After(time.Now()) || regResult.LinkCode == "" {
		dmn.SetInitialLinkCode("", time.Now())
		api.SetState(localapi.StateRunning)
		return
	}

	dmn.SetInitialLinkCode(regResult.LinkCode, linkExpiry)

	linkURL := localapi.BuildLinkURL(frontendURL, regResult.LinkCode)
	logger.InfoContext(ctx, "source registered")

	if svcmgr.Interactive() {
		fmt.Fprintf(os.Stderr, "\n  Link this source: %s\n\n", linkURL)
	}

	if cfg.Daemon.TrayBinaryPath != "" && regResult.Token != "" {
		if trayErr := startTrayProcess(
			filepath.Join(cfg.Daemon.ConfigDir, "env"),
			cfg.Daemon.TrayBinaryPath,
		); trayErr != nil {
			logger.WarnContext(ctx, "launch tray", slog.Any("error", trayErr))
		}
	}
	api.SetRegistered(regResult.LinkCode, linkURL, regResult.LinkCodeExpiresAt)
}

// wireRepairCallback sets up the repair callback on the local API server.
// The repair endpoint unlinks the source over WS and waits for a new link code.
func wireRepairCallback(
	dmn *daemon.Daemon,
	frontendURL string,
	api *localapi.Server,
) {
	api.SetRepairFunc(func(ctx context.Context) (string, string, string, error) {
		unlinkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()

		code, expiresAt, unlinkErr := dmn.RequestUnlink(unlinkCtx)
		if unlinkErr != nil {
			return "", "", "", fmt.Errorf("unlink source: %w", unlinkErr)
		}

		linkURL := localapi.BuildLinkURL(frontendURL, code)
		expiresAtStr := expiresAt.Format(time.RFC3339)

		return code, linkURL, expiresAtStr, nil
	})
}

// Confirm the new process owns the diagnostic endpoint. A successful spawn,
// an unrelated listener or an early /boot response is insufficient.
func confirmStartup(ctx context.Context, port string) error {
	client := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(
			ctx,
			http.MethodGet,
			"http://"+net.JoinHostPort("localhost", port)+"/status",
			nil,
		)
		if err != nil {
			return fmt.Errorf("build status probe: %w", err)
		}
		resp, err := client.Do(req)
		if err == nil {
			var status struct {
				PID int `json:"pid"`
			}
			err = json.NewDecoder(resp.Body).Decode(&status)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusServiceUnavailable && err == nil && status.PID == os.Getpid() {
				if readyErr := selfupdate.ConfirmDaemon(); readyErr != nil {
					return fmt.Errorf("confirm startup: %w", readyErr)
				}
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("replacement status unavailable: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func (life *updateLifecycle) wireRestart(
	ctx context.Context,
	dmn *daemon.Daemon,
	api *localapi.Server,
	svcCfg svcmgr.Config,
	statusPort string,
) {
	dmn.RestoreUpdates(ctx, life.recovery, life.failure)
	if selfupdate.RolledBack(life.failure) {
		dmn.ObserveRollback(life.recovery.DaemonVersion)
	}
	dmn.SetRestartFunc(func(path, _ string) error {
		life.recovery = dmn.Handoff()
		life.restart.RetryTray = life.recovery.TrayVersion
		return life.restart.PrepareContext(ctx, path, true)
	})
	dmn.SetUpdateShutdown(life.stop)
	api.SetRestartFunc(buildRestartFunc(ctx, dmn, func() error {
		// The Linux unit cannot open the user manager's AF_UNIX socket.
		// Use the same standby handoff as Windows, without staging an update.
		if runtime.GOOS != osWindows && runtime.GOOS != osLinux {
			return svcmgr.Control(svcCfg, "restart")
		}
		life.recovery = dmn.Handoff()
		life.restart.RetryTray = life.recovery.TrayVersion
		if err := life.restart.PrepareContext(ctx, life.binary, false); err != nil {
			return fmt.Errorf("prepare restart: %w", err)
		}
		life.stop()
		return nil
	}))
	if life.replacement {
		// Confirm ownership without exposing a healthy status or public
		// boot state before the parent has published this image.
		var ready atomic.Bool
		status := daemon.StatusHandler(dmn)
		api.Handle("/status", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !ready.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprintf(w, `{"pid":%d}`, os.Getpid())
				return
			}
			status.ServeHTTP(w, r)
		}))
		dmn.SetReadyFunc(func() error {
			if err := confirmStartup(ctx, statusPort); err != nil {
				return err
			}
			if life.staged {
				dmn.ObserveInstallation()
			}
			ready.Store(true)
			return nil
		})
	}
}
