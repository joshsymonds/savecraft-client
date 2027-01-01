package daemon

import (
	"context"
	"crypto/rand"
	"runtime"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/version"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

const (
	linuxOS        = "linux"
	healthWindows  = "windows"
	healthInterval = 5 * time.Minute
	healthMinimum  = time.Minute
	healthLimit    = 4096
	// The cloud decodes uint64 values into JavaScript numbers.
	healthMaxExact = 1<<53 - 1
)

// ProcessHealth survives a failed handoff that rebuilds the daemon in the
// same process. No event log, source identity, or per-save telemetry map.
type ProcessHealth struct {
	mu           sync.Mutex
	start        time.Time
	marker       [16]byte
	sequence     uint64
	last         time.Time
	previous     healthSample
	totals       healthTotals
	connected    bool
	daemon, tray componentHealth
	trayVersion  string
}

// NewProcessHealth establishes the baseline once at daemon startup.
func NewProcessHealth() *ProcessHealth {
	health := &ProcessHealth{start: time.Now()}
	rand.Read(health.marker[:])
	return health
}

type healthTotals struct {
	outcomes              [pb.HealthCategory_HEALTH_CATEGORY_OTHER + 1]struct{ retries, failures uint64 }
	confirmed, reconnects uint64
}

func increment(n *uint64) {
	if *n < healthMaxExact {
		*n++
	}
}

func (health *ProcessHealth) failure(category pb.HealthCategory) {
	health.mu.Lock()
	defer health.mu.Unlock()
	increment(&health.totals.outcomes[category].failures)
}

func (health *ProcessHealth) retry(category pb.HealthCategory) {
	health.mu.Lock()
	defer health.mu.Unlock()
	increment(&health.totals.outcomes[category].retries)
}

func (health *ProcessHealth) confirmedUpload() {
	health.mu.Lock()
	defer health.mu.Unlock()
	increment(&health.totals.confirmed)
}

func (health *ProcessHealth) connection(event wsconn.DialEvent) {
	health.mu.Lock()
	defer health.mu.Unlock()
	switch event {
	case wsconn.DialRetry:
		increment(&health.totals.outcomes[pb.HealthCategory_HEALTH_CATEGORY_CONNECT].retries)
	case wsconn.DialFailed:
		increment(&health.totals.outcomes[pb.HealthCategory_HEALTH_CATEGORY_CONNECT].failures)
	case wsconn.DialConnected:
		if health.connected {
			increment(&health.totals.reconnects)
		}
		health.connected = true
	}
}

// Only comparable, bounded values participate in change detection. Uptime,
// RSS and the ticking age of an unchanged backlog are periodic samples.
type healthSample struct {
	healthTotals
	workHealth
	watch        pb.HealthWatchState
	watched      uint32
	plugins      pluginmgr.Releases
	daemon, tray updateObservation
	trayVersion  string
}

func (d *Daemon) healthReport(now time.Time) *pb.SourceHealth {
	health := d.health
	health.mu.Lock()
	tooSoon := health.sequence >= healthMaxExact || (health.sequence != 0 && now.Sub(health.last) < healthMinimum)
	health.mu.Unlock()
	if tooSoon {
		return nil
	}

	var sample healthSample
	if manager, ok := d.plugins.(*pluginmgr.Manager); ok {
		sample.plugins = manager.ActiveReleases()
	}
	if d.mu.TryRLock() {
		sample.watch, sample.watched = d.watchHealth()
		sample.workHealth = d.workHealth()
		d.mu.RUnlock()
	}
	// The process lock never spans sampling, IO, or a delivery lock.
	health.mu.Lock()
	sample.healthTotals = health.totals
	sample.daemon = health.daemon.observation()
	if runtime.GOOS == healthWindows {
		sample.tray, sample.trayVersion = health.tray.observation(), health.trayVersion
	}
	if health.sequence >= healthMaxExact || health.sequence != 0 &&
		(now.Sub(health.last) < healthMinimum || now.Sub(health.last) < healthInterval && sample == health.previous) {
		health.mu.Unlock()
		return nil
	}
	health.sequence++
	seq := health.sequence
	health.previous, health.last = sample, now
	health.mu.Unlock()
	staging := version.StagingRun(d.cfg.Version) != 0
	rss := residentBytes()
	if rss != nil && *rss > healthMaxExact {
		rss = nil
	}
	report := &pb.SourceHealth{
		ResetMarker: append([]byte(nil), health.marker[:]...), ReportSequence: &seq,
		DaemonVersion: publicVersion(d.cfg.Version, staging), TrayVersion: publicVersion(sample.trayVersion, staging),
		Os: healthOS(runtime.GOOS), Arch: healthArch(runtime.GOARCH),
		UptimeSeconds: secondsSince(now, health.start), ResidentMemoryBytes: rss,
		ConfirmedUploadsTotal: proto.Uint64(sample.confirmed), ReconnectsTotal: proto.Uint64(sample.reconnects),
		DaemonUpdate: sample.daemon.report(staging), TrayUpdate: sample.tray.report(staging),
	}
	sample.populate(report, now)
	return report
}

func (s *healthSample) populate(report *pb.SourceHealth, now time.Time) {
	if s.watch != 0 {
		report.WatchState, report.WatchedGames = s.watch.Enum(), proto.Uint32(s.watched)
	}
	if s.known {
		report.PendingWork = proto.Uint32(s.pending)
		report.RetryingWork = proto.Uint32(s.retrying)
		report.FailedWork = proto.Uint32(s.failed)
		if s.pending != 0 {
			report.OldestPendingAgeSeconds = secondsSince(now, s.oldest)
		}
	}
	for _, plugin := range s.plugins {
		if plugin.GameID == "" {
			break
		}
		report.Plugins = append(report.Plugins, &pb.HealthPlugin{GameId: &plugin.GameID, Version: &plugin.Version})
	}
	for i, counts := range s.outcomes {
		category := pb.HealthCategory(i)
		if category == pb.HealthCategory_HEALTH_CATEGORY_UNSPECIFIED ||
			category == pb.HealthCategory_HEALTH_CATEGORY_OTHER {
			continue
		}
		report.Outcomes = append(report.Outcomes, &pb.HealthOutcome{
			Category: category.Enum(), RetriesTotal: &counts.retries, FailuresTotal: &counts.failures,
		})
	}
}

func secondsSince(now, start time.Time) *uint64 {
	if start.IsZero() {
		return nil
	}
	return proto.Uint64(uint64(max(0, now.Sub(start)/time.Second)))
}

func publicVersion(v string, staging bool) *string {
	if version.Public(v) || (staging && version.StagingRun(v) != 0) {
		return &v
	}
	return nil
}

func healthOS(name string) *pb.HealthOS {
	switch name {
	case linuxOS:
		return pb.HealthOS_HEALTH_OS_LINUX.Enum()
	case healthWindows:
		return pb.HealthOS_HEALTH_OS_WINDOWS.Enum()
	}
	return nil
}

func healthArch(name string) *pb.HealthArch {
	switch name {
	case "amd64":
		return pb.HealthArch_HEALTH_ARCH_AMD64.Enum()
	case "arm64":
		return pb.HealthArch_HEALTH_ARCH_ARM64.Enum()
	}
	return nil
}

func (d *Daemon) startSocket(ctx context.Context) {
	if socket, ok := d.ws.(interface{ ObserveDials(func(wsconn.DialEvent)) }); ok {
		socket.ObserveDials(d.health.connection)
		d.observesDials = true
	}
	d.ws.Start(ctx)
}

func (d *Daemon) heartbeat(ctx context.Context) {
	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.sendHeartbeat(ctx)
		}
	}
}

func (d *Daemon) sendHeartbeat(ctx context.Context) {
	session := d.socketSession()
	if ctx.Err() != nil {
		return
	}
	beat := &pb.SourceHeartbeat{}
	if d.ws.IsConnected() {
		beat.Health = d.healthReport(time.Now())
	}
	msg := &pb.Message{Payload: &pb.Message_SourceHeartbeat{SourceHeartbeat: beat}}
	if proto.Size(msg) > healthLimit {
		beat.Health = nil
	}
	d.sendMessage(context.WithValue(ctx, commandSession{}, session), msg)
	d.maybeRefreshLinkCode(ctx)
}
