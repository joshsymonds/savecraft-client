package main

import (
	"errors"
	"log/slog"
	"time"
)

var errDaemonRunning = errors.New("daemon already running")

const (
	supervisorBackoffBase  = 1 * time.Second
	supervisorBackoffMax   = 60 * time.Second
	supervisorBackoffMult  = 2
	supervisorToastAfter   = 3
	supervisorLimit        = 6
	supervisorReadySamples = 3
)

// supervisor tracks daemon health and auto-restarts it when unreachable.
type supervisor struct {
	startDaemon func() error
	toastFunc   func(title, body, clickURL string)
	now         func() time.Time
	logger      *slog.Logger

	attempts            int
	consecutiveReady    int
	consecutiveFailures int
	consecutiveSpawnErr int
	currentBackoff      time.Duration
	lastAttempt         time.Time
	toasted             bool
	spawned             bool
}

func newSupervisor(startDaemon func() error) *supervisor {
	return &supervisor{
		startDaemon: startDaemon,
		toastFunc:   func(_, _, _ string) {}, // no-op default
		now:         time.Now,
	}
}

// onDaemonUnreachable is called when the /boot poll fails.
// It attempts to restart the daemon with exponential backoff.
func (s *supervisor) onDaemonUnreachable() {
	s.consecutiveReady = 0
	if s.attempts >= supervisorLimit {
		// The final launch has now had a chance to answer a boot probe.
		s.spawned = false
		s.warn()
		return
	}
	s.consecutiveFailures++
	now := s.now()

	// First failure always attempts immediately.
	if s.consecutiveFailures == 1 {
		s.tryStart(now)
		return
	}

	// Subsequent failures respect backoff.
	if now.Sub(s.lastAttempt) >= s.currentBackoff {
		s.tryStart(now)
	}
}

// Reflect readiness immediately in the tray, but keep backoff and warnings
// until readiness persists across three polls or the user retries manually.
func (s *supervisor) onDaemonReachable() {
	s.spawned = false
	if s.attempts == 0 {
		return
	}
	s.consecutiveReady++
	if s.consecutiveReady >= supervisorReadySamples {
		s.reset()
	}
}

func (s *supervisor) reset() {
	s.consecutiveReady = 0
	s.attempts = 0
	s.consecutiveFailures = 0
	s.consecutiveSpawnErr = 0
	s.currentBackoff = 0
	s.lastAttempt = time.Time{}
	s.toasted = false
	s.spawned = false
}

// restarting reports whether the supervisor has successfully spawned the daemon
// but hasn't yet received a successful /boot response. Used by the tray to
// show "Starting..." instead of "Offline".
func (s *supervisor) restarting() bool {
	return s.spawned && !s.exhausted()
}

func (s *supervisor) tryStart(now time.Time) {
	s.attempts++
	s.lastAttempt = now

	err := s.startDaemon()
	switch {
	case errors.Is(err, errDaemonRunning):
		// The process is alive but /boot is unavailable. Keep backing off
		// without claiming a restart or counting a failed spawn.
		s.spawned = false
	case err != nil:
		s.consecutiveSpawnErr++
		s.spawned = false

		if s.logger != nil {
			s.logger.Error("supervisor: start daemon failed", slog.Any("error", err))
		}

	default:
		s.spawned = true
		if s.logger != nil {
			s.logger.Info("supervisor: daemon restart initiated")
		}
	}

	// Starting a process is not evidence of readiness. Keep the entire
	// failure budget until the daemon sustains readiness.
	if s.consecutiveSpawnErr >= supervisorToastAfter || s.exhausted() {
		s.warn()
	}

	// Advance backoff for next attempt.
	if s.currentBackoff == 0 {
		s.currentBackoff = supervisorBackoffBase
	} else {
		s.currentBackoff *= supervisorBackoffMult
	}

	if s.currentBackoff > supervisorBackoffMax {
		s.currentBackoff = supervisorBackoffMax
	}
}

func (s *supervisor) exhausted() bool {
	return s.attempts >= supervisorLimit && !s.spawned && s.consecutiveReady == 0
}

func (s *supervisor) warn() {
	if !s.toasted {
		s.toasted = true
		s.toastFunc(
			"Savecraft",
			"Daemon unavailable. Check your connection and retry from the tray or repair Savecraft.",
			"",
		)
	}
}
