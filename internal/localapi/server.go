package localapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync"
	"time"
)

const daemonStartupFailed = "daemon startup failed"

const (
	repairPath         = "/repair"
	retirePath         = "/retire"
	usePostError       = "use POST"
	pluginUpdateFailed = "plugin update failed"
)

// Server is the daemon's local HTTP API server.
// It serves boot status, link info, logs, and control endpoints on localhost.
type Server struct {
	mu         sync.RWMutex
	state      State
	version    string
	generation string
	linked     bool
	linkCode   string
	linkURL    string
	expiresAt  string
	errMsg     string

	ringBuf          *RingBuffer
	shutdownFn       func()
	restartFn        func() error
	repairFn         func(ctx context.Context) (linkCode, linkURL, expiresAt string, err error)
	updatePluginsFn  func(ctx context.Context) ([]string, error)
	updateStatusFn   func() (version, failure string)
	deliveryStatusFn func() string

	mux    *http.ServeMux
	srv    *http.Server
	logger *slog.Logger
}

// NewServer creates a local API server bound to addr.
// Pass nil logger for no-op logging.
func NewServer(addr string, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	} else {
		logger = slog.New(NewDiagnosticHandler(logger.Handler(), ""))
	}

	server := &Server{
		state:  StateStarting,
		mux:    http.NewServeMux(),
		logger: logger,
	}
	server.mux.HandleFunc("/boot", server.handleBoot)
	server.mux.HandleFunc("/link", server.handleLink)
	server.mux.HandleFunc("/logs", server.handleLogs)
	server.mux.HandleFunc("/shutdown", server.handleShutdown)
	server.mux.HandleFunc(retirePath, server.handleShutdown)
	server.mux.HandleFunc("/restart", server.handleRestart)
	server.mux.HandleFunc(repairPath, server.handleRepair)
	server.mux.HandleFunc("/update-plugins", server.handleUpdatePlugins)
	server.srv = &http.Server{
		Addr:              addr,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
		Handler:           server.mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	return server
}

// Start begins serving in a background goroutine.
func (s *Server) Start(version string) error {
	var config net.ListenConfig
	listener, err := config.Listen(context.Background(), "tcp", s.srv.Addr)
	if err != nil {
		return fmt.Errorf("listen on local API: %w", err)
	}
	s.srv.Addr = listener.Addr().String()
	s.version = version
	go func() {
		if serveErr := s.srv.Serve(listener); serveErr != nil && serveErr != http.ErrServerClosed {
			s.logger.Error("local API server failed", slog.Any("error", serveErr))
		}
	}()
	return nil
}

// Addr returns the actual bound address after Start (including an ephemeral port).
func (s *Server) Addr() string { return s.srv.Addr }

// Shutdown gracefully stops the server.
func (s *Server) Shutdown(ctx context.Context) error {
	if err := s.srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("local API shutdown: %w", err)
	}

	return nil
}

// Handle registers an additional handler on the server's mux.
func (s *Server) Handle(pattern string, handler http.Handler) {
	s.mux.Handle(pattern, handler)
}

// SetGeneration identifies which registration this process loaded without exposing credentials.
func (s *Server) SetGeneration(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.generation = id
}

// SetState updates the daemon's lifecycle state.
func (s *Server) SetState(state State) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.reset(state)
}

// reset requires s.mu. Retire the complete previous pairing snapshot.
func (s *Server) reset(state State) {
	s.state = state
	s.linked = false
	s.linkCode, s.linkURL, s.expiresAt, s.errMsg = "", "", "", ""
}

// SetLinked publishes confirmed linkage without exposing the retired code.
func (s *Server) SetLinked() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reset(StateRunning)
	s.linked = true
}

// An expired code is pending refresh, never proof of linkage.
func (s *Server) expireCode() {
	if s.state == StateRegistered {
		expiry, err := time.Parse(time.RFC3339, s.expiresAt)
		if err != nil || !time.Now().Before(expiry) || s.linkCode == "" || s.linkURL == "" {
			s.reset(StateRunning)
		}
	}
}

// SetRegistered marks the daemon as registered with a link code.
func (s *Server) SetRegistered(linkCode, linkURL, expiresAt string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.reset(StateRegistered)
	s.linkCode = linkCode
	s.linkURL = linkURL
	s.expiresAt = expiresAt
}

// SetError marks the daemon as errored with a message.
func (s *Server) SetError(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.reset(StateError)
	switch msg {
	case "configuration failed", registrationFailed, "credential storage failed":
		s.errMsg = msg
	default:
		s.errMsg = daemonStartupFailed
	}
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)

	if err := json.NewEncoder(w).Encode(body); err != nil {
		s.logger.Error("write JSON response", slog.Any("error", err))
	}
}

// The Linux installer matches both responses to the user unit it restarted.
func setInvocationHeader(w http.ResponseWriter) {
	if runtime.GOOS == "linux" {
		if id := os.Getenv("INVOCATION_ID"); id != "" {
			w.Header().Set("X-Savecraft-Invocation", id)
		}
	}
}

func (s *Server) handleBoot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		s.writeJSON(w, http.StatusMethodNotAllowed, OKResponse{Error: "use GET"})

		return
	}

	s.mu.Lock()
	s.expireCode()
	resp := BootResponse{
		Generation: s.generation,
		State:      s.state,
		Version:    s.version,
		Linked:     s.linked,
		Error:      s.errMsg,
	}
	update, delivery := s.updateStatusFn, s.deliveryStatusFn
	s.mu.Unlock()
	if delivery != nil {
		resp.DeliveryStatus = delivery()
	}
	if update != nil {
		resp.PendingVersion, resp.UpdateFailure = update()
	}

	setInvocationHeader(w)
	s.writeJSON(w, http.StatusOK, resp)
}

// SetDeliveryStatusFunc supplies a human-readable upload status without exposing paths.
func (s *Server) SetDeliveryStatusFunc(fn func() string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deliveryStatusFn = fn
}

// SetRingBuffer sets the ring buffer used by GET /logs.
func (s *Server) SetRingBuffer(rb *RingBuffer) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.ringBuf = rb
}

// SetShutdownFunc sets the callback invoked by POST /shutdown.
func (s *Server) SetShutdownFunc(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.shutdownFn = fn
}

// SetRestartFunc sets the callback invoked by POST /restart.
func (s *Server) SetRestartFunc(fn func() error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.restartFn = fn
}

// SetRepairFunc sets the callback invoked by POST /repair.
// The callback should unlink the source and start the wait-for-link flow,
// returning the new link code, URL, and expiry.
func (s *Server) SetRepairFunc(fn func(ctx context.Context) (linkCode, linkURL, expiresAt string, err error)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.repairFn = fn
}

// SetUpdatePluginsFunc sets the callback invoked by POST /update-plugins.
func (s *Server) SetUpdatePluginsFunc(fn func(ctx context.Context) ([]string, error)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.updatePluginsFn = fn
}

// SetUpdateStatusFunc supplies the checked version and safe component failure for GET /boot.
func (s *Server) SetUpdateStatusFunc(fn func() (version, failure string)) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.updateStatusFn = fn
}

func (s *Server) handleUpdatePlugins(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		s.writeJSON(w, http.StatusMethodNotAllowed, UpdatePluginsResponse{Error: usePostError})

		return
	}

	s.mu.RLock()
	fn := s.updatePluginsFn
	s.mu.RUnlock()

	if fn == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, UpdatePluginsResponse{Error: "plugin updates not available"})

		return
	}

	updated, err := fn(r.Context())
	if updated == nil {
		updated = []string{}
	}

	result := UpdatePluginsResponse{Updated: updated}
	if err != nil {
		// Keep the legacy error for older clients. Only expose game IDs,
		// since loader and filesystem errors can contain local paths.
		result.Error = pluginUpdateFailed
		var batch interface{ FailedGames() []string }
		if errors.As(err, &batch) {
			result.Failed = batch.FailedGames()
		}
		s.logger.ErrorContext(r.Context(), pluginUpdateFailed, slog.Any("games", result.Failed))
		s.writeJSON(w, http.StatusInternalServerError, result)
		return
	}

	s.writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleRepair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		s.writeJSON(w, http.StatusMethodNotAllowed, OKResponse{Error: usePostError})

		return
	}

	// Older installers issued bare POSTs automatically on expiry. Require
	// an explicit account-change request from the tray or CLI.
	if r.Header.Get("X-Savecraft-Action") != "change-account" {
		s.writeJSON(
			w,
			http.StatusBadRequest,
			LinkResponse{Error: "use the latest tray or savecraftd repair to change accounts"},
		)
		return
	}

	s.mu.RLock()
	fn := s.repairFn
	s.mu.RUnlock()

	if fn == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, LinkResponse{Error: "repair not available"})

		return
	}

	linkCode, linkURL, expiresAt, err := fn(r.Context())
	if err != nil {
		s.logger.ErrorContext(r.Context(), "repair failed")
		s.writeJSON(w, http.StatusInternalServerError, LinkResponse{Error: "repair failed"})

		return
	}

	s.writeJSON(w, http.StatusOK, LinkResponse{
		LinkCode:  linkCode,
		LinkURL:   linkURL,
		ExpiresAt: expiresAt,
	})
}

func (s *Server) handleLink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		s.writeJSON(w, http.StatusMethodNotAllowed, OKResponse{Error: "use GET"})

		return
	}

	s.mu.Lock()
	s.expireCode()
	status := http.StatusServiceUnavailable
	resp := LinkResponse{Error: "source not yet registered", State: s.state}
	switch {
	case s.linked:
		status = http.StatusNotFound
		resp = LinkResponse{Error: "source was already registered"}
	case s.state == StateRegistered:
		status = http.StatusOK
		resp = LinkResponse{LinkCode: s.linkCode, LinkURL: s.linkURL, ExpiresAt: s.expiresAt}
	case s.state == StateRunning:
		resp.Error = "awaiting account confirmation"
	}
	s.mu.Unlock()
	w.Header().Set("Cache-Control", "no-store")
	setInvocationHeader(w)
	s.writeJSON(w, status, resp)
}

func (s *Server) handleLogs(w http.ResponseWriter, _ *http.Request) {
	s.mu.RLock()
	rb := s.ringBuf
	s.mu.RUnlock()

	if rb == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, OKResponse{Error: "log buffer not available"})

		return
	}

	entries := rb.Entries()
	if entries == nil {
		entries = []LogEntry{}
	}

	s.writeJSON(w, http.StatusOK, LogsResponse{Entries: entries})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		s.writeJSON(w, http.StatusMethodNotAllowed, OKResponse{Error: usePostError})

		return
	}

	s.mu.RLock()
	fn := s.shutdownFn
	generation, state := s.generation, s.state
	s.mu.RUnlock()

	if r.URL.Path == retirePath {
		// An empty ID can identify a running legacy registration, but also a
		// replacement that hasn't loaded its registration yet.
		expected := r.URL.Query()["registrationId"]
		if len(expected) != 1 || expected[0] != generation ||
			(generation == "" && (state == StateStarting || state == StateRegistering)) {
			s.writeJSON(w, http.StatusPreconditionFailed, OKResponse{Error: "daemon registration changed"})
			return
		}
	}
	if fn == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, OKResponse{Error: "shutdown not available"})

		return
	}

	s.writeJSON(w, http.StatusOK, OKResponse{OK: true})

	// Call shutdown after writing the response so the client gets a clean 200.
	go fn()
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		s.writeJSON(w, http.StatusMethodNotAllowed, OKResponse{Error: usePostError})

		return
	}

	s.mu.RLock()
	restartFn := s.restartFn
	s.mu.RUnlock()

	if restartFn == nil {
		s.writeJSON(w, http.StatusServiceUnavailable, OKResponse{Error: "restart not available"})

		return
	}

	if err := restartFn(); err != nil {
		s.logger.ErrorContext(r.Context(), "restart failed", slog.Any("error", err))
		s.writeJSON(w, http.StatusInternalServerError, OKResponse{Error: "restart failed"})

		return
	}

	s.writeJSON(w, http.StatusOK, OKResponse{OK: true})
}
