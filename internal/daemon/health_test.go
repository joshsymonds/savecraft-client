package daemon

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
	"github.com/joshsymonds/savecraft-client/internal/wsconn"
)

func TestHealthWire(t *testing.T) {
	f := newSyncFixture("d2r")
	f.d.cfg.Version = "2.5.5.202612310102030405"
	f.d.cfg.SourceID, f.d.cfg.AuthToken, f.d.cfg.SourceUUID = "private-host", "private-token", "private-id"
	f.d.cfg.Games["local-id"] = GameConfig{Enabled: true, SavePath: "private-path"}
	f.d.sendHeartbeat(t.Context())
	msg := f.ws.sentProto("sourceHeartbeat", 0)
	report := msg.GetSourceHeartbeat().GetHealth()
	if report.GetReportSequence() != 1 || len(report.ResetMarker) != 16 ||
		report.GetDaemonVersion() != f.d.cfg.Version {
		t.Fatal(report)
	}
	if report.ConfirmedUploadsTotal == nil || report.ReconnectsTotal == nil ||
		report.UptimeSeconds == nil {
		t.Fatal(report)
	}
	if report.WatchState != nil || report.WatchedGames != nil ||
		report.PendingWork == nil ||
		report.OldestPendingAgeSeconds != nil ||
		len(report.Plugins) != 0 ||
		report.TrayVersion != nil {
		t.Fatal(report)
	}
	raw, err := proto.Marshal(msg)
	if err != nil || len(raw) > 4096 || bytes.Contains(raw, []byte("private-")) ||
		bytes.Contains(raw, []byte("local-id")) {
		t.Fatalf("unexpected heartbeat %v, %v", msg, err)
	}
	// The previous SourceHeartbeat was an empty message at field 3.
	tag, kind, n := protowire.ConsumeTag(raw)
	if tag != 3 || kind != protowire.BytesType {
		t.Fatal("heartbeat framing changed")
	}
	payload, n := protowire.ConsumeBytes(raw[n:])
	var old emptypb.Empty
	if n < 0 || proto.Unmarshal(payload, &old) != nil || len(old.ProtoReflect().GetUnknown()) == 0 {
		t.Fatal("legacy receiver lost heartbeat")
	}
	var legacy pb.Message
	if proto.Unmarshal([]byte{0x1a, 0}, &legacy) != nil || legacy.GetSourceHeartbeat() == nil ||
		legacy.GetSourceHeartbeat().Health != nil {
		t.Fatal("old sender must have unknown health")
	}
	if healthOS("darwin") != nil || healthArch("386") != nil || healthOS("windows") == nil ||
		healthArch("arm64") == nil {
		t.Fatal("platform mapping")
	}
	if (runtime.GOOS == "windows" || runtime.GOOS == linuxOS) && report.GetResidentMemoryBytes() == 0 {
		t.Fatal("missing current resident memory")
	}
}

func TestHealthCadenceAndReconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		health := f.d.health
		health.connection(wsconn.DialFailed)
		health.connection(wsconn.DialRetry)
		health.connection(wsconn.DialConnected)
		go f.d.heartbeat(t.Context())
		time.Sleep(11 * heartbeatInterval)
		synctest.Wait()
		if countEventType(f.ws, "sourceHeartbeat") != 11 {
			t.Fatal("changed heartbeat traffic")
		}
		report := func(i int) *pb.SourceHealth { return f.ws.sentProto("sourceHeartbeat", i).GetSourceHeartbeat().Health }
		for i := 1; i < 10; i++ {
			if report(i) != nil {
				t.Fatalf("quiet report %d", i)
			}
		}
		if report(0).GetReportSequence() != 1 || report(10).GetReportSequence() != 2 ||
			report(10).GetUptimeSeconds() != 330 {
			t.Fatal("unexpected periodic report")
		}
		f.now = f.now.Add(-24 * time.Hour)
		for range 10000 {
			health.connection(wsconn.DialRetry)
			health.connection(wsconn.DialConnected)
		}
		time.Sleep(2 * heartbeatInterval)
		synctest.Wait()
		got := report(12)
		if report(11) != nil || got.GetReportSequence() != 3 || got.GetReconnectsTotal() != 10000 ||
			got.GetUptimeSeconds() != 390 ||
			!bytes.Equal(got.ResetMarker, report(0).ResetMarker) {
			t.Fatal(got)
		}
		assertOutcome(t, got, pb.HealthCategory_HEALTH_CATEGORY_CONNECT, 10001, 1)
		d := New(Config{Health: health}, nil, nil, nil, f.ws, nil, nil, nil)
		next := d.healthReport(time.Now().Add(healthInterval))
		fresh := newSyncFixture("d2r").d.healthReport(time.Now())
		if next.GetReportSequence() != 4 || next.GetReconnectsTotal() != 10000 ||
			!bytes.Equal(next.ResetMarker, got.ResetMarker) ||
			bytes.Equal(fresh.ResetMarker, got.ResetMarker) {
			t.Fatal("wrong process lifetime")
		}
	})
}

func assertOutcome(t *testing.T, report *pb.SourceHealth, category pb.HealthCategory, retries, failures uint64) {
	t.Helper()
	found := 0
	for _, row := range report.Outcomes {
		if row.GetCategory() == category {
			found++
			if row.RetriesTotal == nil || row.FailuresTotal == nil || row.GetRetriesTotal() != retries ||
				row.GetFailuresTotal() != failures {
				t.Fatalf("want %v retries %d failures %d, got %v", category, retries, failures, row)
			}
		}
	}
	if found != 1 {
		t.Fatalf("got %d rows for %v", found, category)
	}
}

func TestHealthReceiptAndRetry(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		d := f.d
		f.event(t)
		first := f.push(t, 0)
		d.handlePushSaveResult(
			t.Context(),
			&pb.PushSaveResult{
				GameId:            f.game,
				PushId:            first.PushId,
				SaveUuid:          "resolved",
				SnapshotTimestamp: timestamppb.Now(),
			},
		)
		f.reject(t, first, pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
		f.reject(t, first, pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE)
		f.event(t)
		now := time.Now()
		start := d.healthReport(now)
		assertOutcome(t, start, pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_RETRYABLE, 0, 1)
		if start.GetPendingWork() != 1 || start.GetRetryingWork() != 1 || start.GetConfirmedUploadsTotal() != 0 {
			t.Fatal(start)
		}
		f.tick(t, time.Second)
		f.reject(t, f.push(t, 1), pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED) // missing UUID
		f.tick(t, 2*time.Second)
		f.tick(t, ackTimeout)
		mid := d.healthReport(now.Add(time.Minute))
		assertOutcome(t, mid, pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_RETRYABLE, 2, 2)
		assertOutcome(t, mid, pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_TIMEOUT, 0, 1)
		if mid.GetConfirmedUploadsTotal() != 0 || mid.GetOldestPendingAgeSeconds() != 60 {
			t.Fatal(mid)
		}
		f.tick(t, 4*time.Second)
		for _, i := range []int{0, 1, 2, 3, 3} {
			ackPush(t, d, f.ws, i)
		}
		done := d.healthReport(now.Add(2 * time.Minute))
		assertOutcome(t, done, pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_TIMEOUT, 1, 1)
		if done.GetConfirmedUploadsTotal() != 1 || done.GetPendingWork() != 0 || done.OldestPendingAgeSeconds != nil {
			t.Fatal(done)
		}
	})
}

func TestHealthReadParseTransportAndParking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSyncFixture("d2r")
		f.fs.readErrs = map[string]error{f.member: errors.New("private failure")}
		f.event(t)
		f.fs.readErrs = nil
		f.runner.errors = map[string]error{f.game: errors.New("private parse error")}
		time.Sleep(time.Minute)
		f.tick(t, time.Second)
		f.tick(t, 2*time.Second)
		f.runner.errors = nil
		f.ws.failNextSend = errors.New("private network error")
		f.tick(t, 4*time.Second)
		mid := f.d.healthReport(time.Now())
		assertOutcome(t, mid, pb.HealthCategory_HEALTH_CATEGORY_READ, 3, 3)
		assertOutcome(t, mid, pb.HealthCategory_HEALTH_CATEGORY_PARSE, 2, 2)
		assertOutcome(t, mid, pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_TRANSPORT, 0, 1)
		if mid.GetOldestPendingAgeSeconds() != 60 || mid.GetPendingWork() != 1 || mid.GetRetryingWork() != 1 {
			t.Fatal(mid)
		}
		f.tick(t, time.Second)
		f.reject(t, f.push(t, 0), pb.PushSaveError_PUSH_SAVE_ERROR_INVALID_INPUT)
		time.Sleep(time.Minute)
		f.event(t)
		parked := f.d.healthReport(time.Now())
		assertOutcome(t, parked, pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_TRANSPORT, 1, 1)
		assertOutcome(t, parked, pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_REJECTED, 0, 1)
		assertOutcome(t, parked, pb.HealthCategory_HEALTH_CATEGORY_PARSE, 2, 2)
		if parked.GetPendingWork() != 0 || parked.GetRetryingWork() != 0 || parked.GetFailedWork() != 1 ||
			parked.OldestPendingAgeSeconds != nil ||
			strings.Contains(parked.String(), "private") {
			t.Fatal(parked)
		}
	})
}

func TestHealthWorkAgeAndLimits(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	queue := &fileQueue{jobs: make(map[gamePath]fileJob)}
	d.work = queue
	f.event(t)
	f.event(t)
	start := queue.jobs[f.key()].entered
	queue.pop()
	scan := d.beginWork(f.game, f.path, false, queue.active.entered)
	f.event(t)
	d.pending[gamePath{"game", "old-failed"}] = &pendingSave{scan: &saveScan{entered: start.Add(-time.Hour)}}
	got := d.healthReport(start.Add(91 * time.Second))
	if got.GetPendingWork() != 1 || got.GetFailedWork() != 1 || got.GetOldestPendingAgeSeconds() != 91 {
		t.Fatal(got)
	}
	d.endScan(scan)
	for i := range healthWorkLimit + 1 {
		queue.jobs[gamePath{"local", fmt.Sprint(i)}] = fileJob{}
	}
	got = d.healthReport(start.Add(10 * time.Minute))
	if got.PendingWork != nil || got.FailedWork != nil || got.OldestPendingAgeSeconds != nil {
		t.Fatal("partial count")
	}
	if allocs := testing.AllocsPerRun(100, func() { d.workHealth() }); allocs != 0 {
		t.Fatalf("over-budget sample allocated %v", allocs)
	}
}

func TestHealthWatchState(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	d.scanGame(t.Context(), f.game, d.cfg.Games[f.game], true)
	if state, n := d.watchHealth(); state != pb.HealthWatchState_HEALTH_WATCH_STATE_ACTIVE || n != 1 {
		t.Fatal(state, n)
	}
	d.watchFailure(t.Context(), errors.New("private loss"))
	if state, n := d.watchHealth(); state != pb.HealthWatchState_HEALTH_WATCH_STATE_DEGRADED || n != 1 {
		t.Fatal(state, n)
	}
	d.reconcile(t.Context())
	assertOutcome(t, d.healthReport(time.Now()), pb.HealthCategory_HEALTH_CATEGORY_WATCH, 1, 1)
	d.watcher = &failingWatcher{newFakeWatcher(), map[string]bool{d.cfg.Games[f.game].SavePath: true}}
	d.reconcile(t.Context())
	if state, n := d.watchHealth(); state != pb.HealthWatchState_HEALTH_WATCH_STATE_DEGRADED || n != 0 {
		t.Fatal(state, n)
	}
	d.monitoring[f.game] = monitorState{}
	if state, n := d.watchHealth(); state != pb.HealthWatchState_HEALTH_WATCH_STATE_FAILED || n != 0 {
		t.Fatal(state, n)
	}
	clear(d.cfg.Games)
	if state, n := d.watchHealth(); state != pb.HealthWatchState_HEALTH_WATCH_STATE_IDLE || n != 0 {
		t.Fatal(state, n)
	}
}

func TestHealthBounds(t *testing.T) {
	f := newSyncFixture("d2r")
	health := f.d.health
	health.sequence = healthMaxExact - 1
	health.totals.confirmed = healthMaxExact
	health.confirmedUpload()
	health.totals.reconnects = healthMaxExact
	f.d.cfg.Version = "123456789012345678.1234567890123"
	for i := range health.totals.outcomes {
		health.totals.outcomes[i].retries = healthMaxExact
		health.totals.outcomes[i].failures = healthMaxExact
	}
	health.failure(pb.HealthCategory_HEALTH_CATEGORY_PARSE)
	health.retry(pb.HealthCategory_HEALTH_CATEGORY_PARSE)
	report := f.d.healthReport(time.Now())
	assertOutcome(t, report, pb.HealthCategory_HEALTH_CATEGORY_PARSE, healthMaxExact, healthMaxExact)
	if report.GetReportSequence() != healthMaxExact || report.GetConfirmedUploadsTotal() != healthMaxExact ||
		f.d.healthReport(time.Now().Add(time.Hour)) != nil {
		t.Fatal("counter or sequence wrapped")
	}
	report.TrayVersion = report.DaemonVersion
	report.DaemonUpdate = &pb.HealthUpdate{
		Stage:           pb.HealthUpdateStage_HEALTH_UPDATE_STAGE_FAILED.Enum(),
		FailureCategory: pb.HealthCategory_HEALTH_CATEGORY_UPDATE_VERIFY.Enum(),
		TargetVersion:   report.DaemonVersion,
	}
	report.TrayUpdate = report.DaemonUpdate
	var sample healthSample
	for i := range sample.plugins {
		sample.plugins[i] = pluginmgr.Activation{GameID: fmt.Sprintf("game%028d", i), Version: f.d.cfg.Version}
	}
	report.Outcomes = nil
	sample.healthTotals = health.totals
	sample.populate(report, time.Now())
	msg := &pb.Message{Payload: &pb.Message_SourceHeartbeat{SourceHeartbeat: &pb.SourceHeartbeat{Health: report}}}
	if size := proto.Size(msg); size > 4096 || len(report.Plugins) != 32 || len(report.Outcomes) > 16 {
		t.Fatal(size)
	} else {
		t.Logf("large heartbeat %d bytes", size)
	}
}

func TestHealthBusyAndUnknown(t *testing.T) {
	d := newSyncFixture("d2r").d
	d.cfg.Version = "0.0.0-dev.42.private"
	d.checking("")
	d.checked(&CheckResult{Daemon: &UpdateInfo{Version: "private-name"}}, nil)
	now := time.Now()
	reports := 0
	for i := range 1200 {
		d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_READ)
		report := d.healthReport(now.Add(time.Duration(i) * time.Second))
		if report != nil {
			reports++
			if i%60 != 0 || report.DaemonVersion != nil || report.GetDaemonUpdate().TargetVersion != nil {
				t.Fatal(i, report)
			}
		}
	}
	if reports != 20 {
		t.Fatal(reports)
	}
	if n := testing.AllocsPerRun(1000, func() {
		d.health.retry(pb.HealthCategory_HEALTH_CATEGORY_READ)
		d.healthReport(now.Add(1199 * time.Second))
	}); n != 0 {
		t.Fatal("rate-limited event allocated", n)
	}
	// A future enum is distinct from UNSPECIFIED, a known numeric zero and an absent counter.
	row := &pb.HealthOutcome{Category: pb.HealthCategory(999).Enum(), RetriesTotal: proto.Uint64(0)}
	data, err := proto.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var got pb.HealthOutcome
	if proto.Unmarshal(data, &got) != nil || got.GetCategory() != 999 || got.RetriesTotal == nil ||
		got.FailuresTotal != nil {
		t.Fatal(&got)
	}
}

func BenchmarkHealthSample(b *testing.B) {
	for _, n := range []int{0, healthWorkLimit, healthWorkLimit + 1} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			d := newSyncFixture("d2r").d
			now := time.Now()
			for i := range n {
				d.pending[gamePath{"game", fmt.Sprint(i)}] = &pendingSave{scan: &saveScan{entered: now}, due: now}
			}
			d.healthReport(now)
			b.ReportAllocs()
			for b.Loop() {
				if d.healthReport(now.Add(time.Minute)) != nil {
					b.Fatal("unchanged sample triggered report")
				}
			}
		})
	}
}

func TestHealthStagingReleases(t *testing.T) {
	const current = "0.0.0-dev.62.dc07b4a"
	const next = "0.0.0-dev.94.abc1234"
	d := newSyncFixture("d2r").d
	d.cfg.Version = current
	d.checked(&CheckResult{Daemon: &UpdateInfo{Version: next}}, nil)
	r := d.healthReport(time.Now())
	if r.GetDaemonVersion() != current || r.GetDaemonUpdate().GetTargetVersion() != next {
		t.Fatal("missing staging versions", r)
	}
	prod := newSyncFixture("d2r").d
	prod.cfg.Version = "2.6.0"
	prod.checked(&CheckResult{Daemon: &UpdateInfo{Version: next}}, nil)
	if r = prod.healthReport(time.Now()); r.GetDaemonUpdate().TargetVersion != nil || r.GetDaemonVersion() != "2.6.0" {
		t.Fatal("staging version exposed in production", r)
	}
}

func TestHealthNewWorkOverParkedSave(t *testing.T) {
	bothUnits(t, func(t *testing.T, f *syncFixture) {
		t.Helper()
		synctest.Test(t, func(t *testing.T) {
			f.event(t)
			f.reject(t, f.push(t, 0), pb.PushSaveError_PUSH_SAVE_ERROR_INVALID_INPUT)
			time.Sleep(time.Hour)
			queue := &fileQueue{jobs: make(map[gamePath]fileJob)}
			f.d.work = queue
			f.edit("B")
			f.event(t)
			f.event(t)
			time.Sleep(time.Minute)
			report := f.d.healthReport(time.Now())
			if report.GetPendingWork() != 1 || report.GetOldestPendingAgeSeconds() != 60 ||
				report.GetRetryingWork() != 0 || report.GetFailedWork() != 1 {
				t.Errorf("queued over parked input: %v", report)
			}
			job := queue.pop()
			scan := f.d.beginWork(job.game, job.path, job.directory, job.entered)
			if work := f.d.workHealth(); work.pending != 1 || time.Since(work.oldest) != time.Minute {
				t.Errorf("active scan over parked input: %+v", work)
			}
			f.d.endScan(scan)
			f.d.processFile(t.Context(), job)
			ackPush(t, f.d, f.ws, 1)
			if work := f.d.workHealth(); work.pending != 0 || work.failed != 0 {
				t.Fatalf("settled work: %+v", work)
			}
		})
	})
}

// A slow local step before the write cannot consume the server's ACK window.
func TestHealthUploadDeadlineAtAdmission(t *testing.T) {
	f := newSyncFixture("d2r")
	d := f.d
	done := make(chan struct{})
	d.compressionMu.Lock()
	go func() {
		defer close(done)
		d.parseScan(t.Context(), d.beginScan(f.game, f.path), "Hammerdin.d2s", nil, true)
	}()
	func() {
		defer func() { d.compressionMu.Unlock(); <-done }()
		waitFor(t, func() bool {
			d.mu.RLock()
			defer d.mu.RUnlock()
			return len(d.attempts) == 1
		})
		f.now = f.now.Add(2 * ackTimeout)
		if len(d.dueSaves()) != 0 {
			t.Fatal("retry before admission")
		}
		if s := d.deliveryStatus(); s.Failed != 0 || s.Pending != 1 || s.Retrying != 0 {
			t.Fatalf("stalled before admission: %+v", s)
		}
	}()
	first := f.push(t, 0)
	f.tick(t, ackTimeout-time.Millisecond)
	if d.attempts[first.GetPushId()] == nil {
		t.Fatal("first attempt did not get its full deadline")
	}
	f.tick(t, time.Millisecond)
	if d.attempts[first.GetPushId()] != nil {
		t.Fatal("missing timeout after admission")
	}
	assertOutcome(t, d.healthReport(time.Now()), pb.HealthCategory_HEALTH_CATEGORY_UPLOAD_TIMEOUT, 0, 1)
}
