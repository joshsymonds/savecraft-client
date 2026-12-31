package daemon

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

const (
	ackTimeout = 30 * time.Second
	maxRetries = 5
	retryBatch = 8
)

// A scan is also a cancellation token. Removal, reload, reconnect and a
// subsequent observation of this path can invalidate it during IO or WASM.
type saveScan struct {
	session      uint64
	modified     time.Time
	order        uint64
	ranked       bool
	gameID, path string
	directory    bool
	generation   uint64
	input        [32]byte
	uncertain    bool // the owning scan may have committed without a receipt
	retries      int
	parseRetries int
	stamps       map[string]fileStamp
}

// Keep only digests while waiting. The file or directory on disk is the
// durable queue. Retries always read the current save, including edits for
// which we missed the watcher event.
type pendingSave struct {
	scan      *saveScan
	candidate *sectionHashCache
	id        string
	millis    int64
	problem   string
	due       time.Time // ACK deadline or next retry. Zero parks this input.
	rejected  bool
	queued    bool
}

type sectionHashCache struct {
	gameID, saveName string
	generation       uint64
	directory        bool
	input            [32]byte
	stamps           map[string]fileStamp
	hashes           map[string][32]byte
}

func (d *Daemon) socketSession() uint64 {
	if socket, ok := d.ws.(interface{ Session() uint64 }); ok {
		return socket.Session()
	}
	return 0
}

func (d *Daemon) beginScan(gameID, path string, directory bool) *saveScan {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sequence++
	scan := &saveScan{
		session:    d.socketSession(),
		order:      d.sequence,
		gameID:     gameID,
		path:       path,
		directory:  directory,
		generation: d.pluginGenerations[gameID],
	}
	d.scans[scan.key()] = scan
	return scan
}

func (d *Daemon) endScan(scan *saveScan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current(scan) {
		delete(d.scans, scan.key())
	}
}

// All state transitions below are protected by d.mu. Never hold it over
// filesystem access, plugin execution or network writes.
func (d *Daemon) current(scan *saveScan) bool {
	return d.scans[scan.key()] == scan && d.pluginGenerations[scan.gameID] == scan.generation
}

func (d *Daemon) forgetPending(path gamePath) {
	if pending := d.pending[path]; pending != nil {
		delete(d.attempts, pending.id)
		delete(d.pending, path)
	}
}

func (d *Daemon) releaseSave(path gamePath) {
	if key, ok := d.ownedSave[path]; ok {
		delete(d.owners, key)
		delete(d.ownedSave, path)
	}
}

// A confirmed input shortcut is valid only for the path that still
// represents the latest revision of the logical save in this session.
func (d *Daemon) confirmedInput(scan *saveScan) *sectionHashCache {
	ack := d.lastPushedSectionHashes[scan.key()]
	if ack == nil || ack.gameID != scan.gameID || ack.generation != scan.generation ||
		ack.directory != scan.directory ||
		d.pending[scan.key()] != nil {
		return nil
	}
	owner := d.owners[saveKey{canonicalGame(scan.gameID), ack.saveName}]
	if owner == nil || owner.key() != scan.key() {
		return nil
	}
	return ack
}

func (d *Daemon) forgetSave(path gamePath) {
	if cache := d.convertedFor; cache != nil {
		p := d.pending[path]
		if d.lastPushedSectionHashes[path] == cache || (p != nil && p.candidate == cache) {
			d.convertedFor, d.convertedSections = nil, nil
		}
	}
	d.releaseSave(path)
	delete(d.scans, path)
	d.forgetPending(path)
	delete(d.lastPushedSectionHashes, path)
	delete(d.parseFailures, path)
	delete(d.lastKnownSaveNames, path)
}

// prepareInput compares actual bytes, never just size or mtime. A pending
// attempt is not a baseline, even when the file reverts to acknowledged bytes.
func (d *Daemon) prepareInput(scan *saveScan, input [32]byte) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.current(scan) {
		return false
	}
	scan.input = input
	path := scan.key()
	// A byte-identical observation still changes slot priority.
	if key, ok := d.ownedSave[path]; ok && scan.ranked {
		d.owners[key].modified = scan.modified
	}
	ack := d.confirmedInput(scan)
	if ack != nil && ack.input == input && d.parseFailures[path].gameID == "" {
		ack.stamps = scan.stamps
		return false
	}
	if d.deliveryBlocked(scan.session) {
		// Keep offline edits visible without replacing an uncertain revision.
		// dueSaves waits for account confirmation before rereading the path.
		if d.pending[path] == nil {
			d.pending[path] = &pendingSave{scan: scan, queued: true, due: d.now()}
		}
		d.deferredScan = true
		return false
	}
	if pending := d.pending[path]; pending != nil {
		return d.replacePending(scan, pending)
	}
	return true
}

func (pending *pendingSave) sameInput(scan *saveScan) bool {
	return pending.scan.gameID == scan.gameID && pending.scan.generation == scan.generation &&
		pending.scan.directory == scan.directory && pending.scan.input == scan.input
}

// replacePending decides whether to run the guest now or leave a single
// retry scheduled for this path. Caller holds d.mu.
func (d *Daemon) replacePending(scan *saveScan, pending *pendingSave) bool {
	path := scan.key()
	same := pending.sameInput(scan)
	if pending.queued && pending.due.After(d.now()) {
		return false
	}
	if same && (pending.rejected || pending.candidate != nil) {
		if pending.id != "" || pending.due.IsZero() || d.now().Before(pending.due) {
			// Only the retry ticker expires an in-flight attempt. Repeated
			// watcher events cannot bypass the timeout and retry budget.
			return false
		}
	}
	if same {
		scan.retries = pending.scan.retries
		scan.parseRetries = pending.scan.parseRetries
	}
	// An earlier write might already have committed. Retire it before
	// running the guest so a late response cannot bless this observation.
	d.forgetPending(path)
	delete(d.lastPushedSectionHashes, path)
	if !same && pending.candidate != nil && pending.due.After(d.now()) {
		// Coalesce a burst behind an outstanding or failed write. The
		// next tick reads the latest contents, not the first edit.
		d.pending[path] = &pendingSave{scan: scan, queued: true, due: d.now().Add(time.Second)}
		return false
	}
	return true
}

func (d *Daemon) scheduleRetry(pending *pendingSave) {
	delete(d.attempts, pending.id)
	pending.id = ""
	pending.due = time.Time{}
	// A recovered parser still has the entire upload retry budget.
	retries := &pending.scan.retries
	if pending.candidate == nil {
		retries = &pending.scan.parseRetries
	}
	if *retries < maxRetries {
		pending.due = d.now().Add(time.Second << *retries)
		(*retries)++
	}
	d.pending[pending.scan.key()] = pending
}

// Read, archive and guest errors never populate the acknowledged cache.
// An explicit observation can retry these immediately, independently of
// notification deduplication.
func (d *Daemon) failedScan(scan *saveScan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.current(scan) {
		return
	}
	if pending := d.pending[scan.key()]; pending != nil {
		scan.parseRetries = pending.scan.parseRetries
		scan.retries = pending.scan.retries
		d.forgetPending(scan.key())
		delete(d.lastPushedSectionHashes, scan.key())
	}
	d.scheduleRetry(&pendingSave{scan: scan})
}

// A reconnect (all games) or explicit rescan (one game) starts a new
// retry window. Permanent rejections remain parked for identical inputs.
func (d *Daemon) resetPending(gameID string) {
	d.lockDelivery()
	defer d.mu.Unlock()
	d.resetPendingLocked(gameID)
}

func (d *Daemon) resetPendingLocked(gameID string) {
	for path, scan := range d.scans {
		if gameID == "" || gameID == scan.gameID {
			delete(d.scans, path)
		}
	}
	for path, pending := range d.pending {
		if pending.rejected || (gameID != "" && gameID != pending.scan.gameID) {
			continue
		}
		delete(d.lastPushedSectionHashes, path)
		delete(d.attempts, pending.id)
		pending.id = ""
		pending.problem = ""
		pending.scan.retries = 0
		pending.scan.parseRetries = 0
		pending.due = d.now()
	}
}

func (d *Daemon) retrySaves(ctx context.Context) {
	if !d.ws.IsConnected() {
		return
	}
	for _, pending := range d.dueSaves() {
		if ctx.Err() != nil {
			return
		}
		d.retrySave(ctx, pending)
	}
}

func (d *Daemon) dueSaves() []*pendingSave {
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deliveryBlocked(d.socketSession()) {
		return nil
	}
	var due []*pendingSave
	for _, pending := range d.pending {
		if pending.due.IsZero() || pending.due.After(now) {
			continue
		}
		if pending.id != "" {
			// A timeout is ambiguous, including after a server commit.
			d.scheduleRetry(pending)
			continue
		}
		due = append(due, pending)
		if len(due) == retryBatch {
			break
		}
	}
	return due
}

func (d *Daemon) retrySave(ctx context.Context, pending *pendingSave) {
	scan := pending.scan
	d.mu.RLock()
	cfg, ok := d.cfg.Games[scan.gameID]
	monitor, monitored := d.monitoring[scan.gameID]
	current := d.pending[scan.key()] == pending && d.pluginGenerations[scan.gameID] == scan.generation
	d.mu.RUnlock()
	if !current {
		return
	}
	if !ok || !cfg.Enabled || isExcludedSave(filepath.Base(scan.path), cfg.ExcludeSaves) {
		d.mu.Lock()
		if d.pending[scan.key()] == pending {
			d.forgetSave(scan.key())
		}
		d.mu.Unlock()
		return
	}
	if !scan.directory {
		job := fileJob{game: scan.gameID, path: scan.path, generation: scan.generation, quiet: true}
		d.queueFile(ctx, job, pending)
		return
	}
	// Replay with the same contract as a live directory event. The registry
	// can filter a newer offer while the active parser remains unchanged.
	info := monitor.info
	if !monitored {
		info, _ = d.pluginUnitInfo(ctx, scan.gameID)
	}
	if info.Unit != unitDirectory {
		d.mu.Lock()
		if d.pending[scan.key()] == pending {
			d.scheduleRetry(pending)
		}
		d.mu.Unlock()
		return
	}
	d.queueFile(
		ctx,
		fileJob{
			game:       scan.gameID,
			path:       scan.path,
			generation: scan.generation,
			quiet:      true,
			directory:  true,
			members:    info.Members,
			exclude:    append(slices.Clone(cfg.ExcludeDirs), info.ExcludeDirs...),
		},
		pending,
	)
}

// Only reuse the conversion. An edit can match the previous local output
// even though another device has since changed the stored snapshot.
func (d *Daemon) converted(scan *saveScan, cache *sectionHashCache) []*pb.GameSection {
	d.mu.RLock()
	defer d.mu.RUnlock()
	prev := d.confirmedInput(scan)
	if prev != nil && prev == d.convertedFor && maps.Equal(prev.hashes, cache.hashes) {
		return d.convertedSections
	}
	return nil
}

// A missing sections object or a dropped member is not a complete empty
// snapshot. Validate the entire parse before advertising membership.
func (d *Daemon) buildSnapshot(scan *saveScan, state *GameState) (*sectionHashCache, *pb.PushSave, error) {
	if state == nil || state.Sections == nil {
		return nil, nil, fmt.Errorf("missing sections in parser result")
	}
	// The wire identity omits the parser's game. Check it before applying
	// a sticky name or advertising authoritative section membership.
	if state.Identity.GameID == "" || canonicalGame(state.Identity.GameID) != canonicalGame(scan.gameID) {
		return nil, nil, errors.New("missing or mismatched game identity in parser result")
	}
	push := &pb.PushSave{Identity: toProtoIdentity(state.Identity), Summary: state.Summary}
	cache := &sectionHashCache{
		gameID:     scan.gameID,
		generation: scan.generation,
		directory:  scan.directory,
		input:      scan.input,
		stamps:     scan.stamps,
		hashes:     make(map[string][32]byte, len(state.Sections)),
	}
	for name, section := range state.Sections {
		cache.hashes[name] = sectionDigest(section)
	}
	if len(state.Identity.Extra) > 0 && push.Identity.Extra == nil {
		return nil, nil, errors.New("invalid save identity")
	}
	if converted := d.converted(scan, cache); converted != nil {
		push.Sections = converted
		return cache, push, nil
	}
	if err := validateSnapshot(state); err != nil {
		return nil, nil, err
	}
	names := slices.Sorted(maps.Keys(state.Sections))
	sections := make([]*pb.GameSection, 0, len(names))
	for _, name := range names {
		section := state.Sections[name]
		var obj map[string]any
		if json.Unmarshal(section.Data, &obj) != nil || obj == nil {
			return nil, nil, fmt.Errorf("invalid section %q", name)
		}
		data, err := structpb.NewStruct(obj)
		if err != nil {
			return nil, nil, fmt.Errorf("section %q: %w", name, err)
		}
		sec := &pb.GameSection{Name: name, Description: section.Description, Data: data}
		sections = append(sections, sec)
	}
	push.Sections = sections
	return cache, push, nil
}

func (scan *saveScan) olderThan(prev *saveScan) bool {
	return prev.path != scan.path && scan.ranked &&
		(prev.modified.After(scan.modified) || prev.modified.Equal(scan.modified) && prev.path < scan.path)
}

// claimSave orders snapshots by the receiver's logical identity. Retiring
// the previous path also retires its ACK, retry and input shortcut.
// Caller holds d.mu.
func (d *Daemon) claimSave(scan *saveScan, cache *sectionHashCache, millis int64) (int64, bool) {
	key := saveKey{canonicalGame(scan.gameID), cache.saveName}
	// The path no longer represents its former save even if this candidate
	// is removed or loses to a newer slot of the new save.
	if old, ok := d.ownedSave[scan.key()]; ok && old != key {
		d.releaseSave(scan.key())
		delete(d.lastPushedSectionHashes, scan.key())
	}
	if _, removed := d.removedSaves[key]; removed {
		d.pending[scan.key()] = &pendingSave{
			scan:      scan,
			candidate: cache,
			rejected:  true,
			problem:   "save removed on server",
		}
		return 0, false
	}
	prev := d.owners[key]
	if prev != nil {
		if scan.olderThan(prev) || prev.order > scan.order {
			return 0, false
		}
		if prev.key() != scan.key() {
			d.releaseSave(prev.key())
			d.forgetPending(prev.key())
			delete(d.lastPushedSectionHashes, prev.key())
		}
	}
	// The owner survives failed reads and reconnects during a retry. Reuse
	// its time only for the same uncertain input, so a replay cannot displace
	// an intervening edit from another source. Fresh revisions must advance
	// even when the clock stalls or moves backwards.
	if last, ok := d.lastSnapshot[key]; ok {
		if prev != nil && prev.uncertain && prev.key() == scan.key() && prev.input == scan.input {
			millis = last
		} else {
			millis = max(millis, last+1)
		}
	}
	d.ownedSave[scan.key()] = key
	d.owners[key] = scan
	d.lastSnapshot[key] = millis
	scan.uncertain = true
	return millis, true
}

// lockDelivery acquires d.mu for a change that retires uploads. A write
// still being prepared will fail its final check. An admitted write must
// finish first, without holding up Status or unrelated receipts on d.mu.
func (d *Daemon) lockDelivery() {
	d.mu.Lock()
	for d.writing != nil {
		done := d.writing
		d.mu.Unlock()
		<-done
		d.mu.Lock()
	}
}

// Parse notices, including status callbacks, belong to the same scan and
// socket as the snapshot. Only suppress a repeated failure after a real send.
func (d *Daemon) sendScanMessage(ctx context.Context, scan *saveScan, msg *pb.Message) bool {
	data, err := proto.Marshal(msg)
	if err == nil {
		err = d.compressAndSend(data, func(frame []byte) error {
			return d.sendScanFrame(ctx, scan, nil, frame)
		})
	}
	if err != nil {
		d.log.WarnContext(ctx, "failed to send parse notice", slog.Any("error", err))
	}
	return err == nil
}

// compressionMu serializes admission through the end of the write.
// Check after compression, then release d.mu for network I/O.
func (d *Daemon) sendScanFrame(ctx context.Context, scan *saveScan, attempt *pendingSave, frame []byte) error {
	d.mu.Lock()
	if !d.current(scan) || d.deliveryBlocked(scan.session) || scan.session != d.socketSession() || ctx.Err() != nil ||
		(attempt != nil && d.attempts[attempt.id] != attempt) {
		d.mu.Unlock()
		return errors.New("save scan retired")
	}
	d.writing = make(chan struct{})
	d.mu.Unlock()
	err := d.sendSession(scan.session, frame)
	d.mu.Lock()
	close(d.writing)
	d.writing = nil
	d.mu.Unlock()
	return err
}

func (d *Daemon) pushState(ctx context.Context, scan *saveScan, cache *sectionHashCache, push *pb.PushSave) {
	// The local plugin update API may rescan concurrently with the event
	// loop. Serialize the final check and writes in observation order.
	d.pushMu.Lock()
	defer d.pushMu.Unlock()
	d.mu.Lock()
	if !d.current(scan) || ctx.Err() != nil || scan.session != d.socketSession() || d.deliveryBlocked(scan.session) {
		d.mu.Unlock()
		return
	}
	now := d.now()
	millis, claimed := d.claimSave(scan, cache, now.UnixMilli())
	if !claimed {
		d.mu.Unlock()
		return
	}
	d.convertedFor, d.convertedSections = cache, push.Sections
	delete(d.lastPushedSectionHashes, scan.key())
	pending := &pendingSave{
		scan:      scan,
		candidate: cache,
		id:        rand.Text(),
		millis:    millis,
		due:       now.Add(ackTimeout),
	}
	id := pending.id
	d.pending[scan.key()] = pending
	d.attempts[id] = pending
	d.mu.Unlock()

	push.ParsedAt = timestamppb.New(time.UnixMilli(millis))
	push.GameId = canonicalGame(scan.gameID)
	push.FileName = filepath.Base(scan.path)
	push.AllSectionNames = slices.Sorted(maps.Keys(cache.hashes))
	push.SectionNamesComplete = proto.Bool(true)
	push.PushId = &id
	msg := &pb.Message{Payload: &pb.Message_PushSave{PushSave: push}}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err == nil {
		err = d.compressAndSend(data, func(frame []byte) error {
			return d.sendScanFrame(ctx, scan, pending, frame)
		})
	}
	if err != nil {
		d.mu.Lock()
		if d.attempts[id] == pending {
			d.scheduleRetry(pending)
		}
		d.mu.Unlock()
		d.log.WarnContext(ctx, "save write failed", slog.Any("error", err))
	}
}

// A legacy receipt cannot identify an attempt. Leave it outstanding for
// bounded retry and surface failure if the receiver never echoes IDs.
func (d *Daemon) matchResult(result *pb.PushSaveResult) *pendingSave {
	pending := d.attempts[result.GetPushId()]
	if pending == nil || pending.scan.session != d.socketSession() || result.GetPushId() == "" ||
		canonicalGame(pending.scan.gameID) != canonicalGame(result.GameId) {
		return nil
	}
	key := saveKey{canonicalGame(result.GameId), pending.candidate.saveName}
	if d.owners[key] != pending.scan {
		return nil
	}
	return pending
}

func (d *Daemon) handlePushSaveResult(ctx context.Context, result *pb.PushSaveResult) {
	if result.Error == pb.PushSaveError_PUSH_SAVE_ERROR_GAME_REMOVED {
		d.lockDelivery()
	} else {
		d.mu.Lock()
	}
	pending := d.matchResult(result)
	if pending == nil || d.pluginGenerations[pending.scan.gameID] != pending.scan.generation {
		d.mu.Unlock()
		return
	}
	path := pending.scan.key()
	switch result.Error {
	case pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED:
		switch {
		case strings.TrimSpace(result.SaveUuid) == "":
			d.scheduleRetry(pending)
		case !result.SnapshotTimestamp.IsValid() || result.SnapshotTimestamp.AsTime().UnixMilli() != pending.millis:
			d.mu.Unlock()
			return
		default:
			pending.scan.uncertain = false
			d.lastPushedSectionHashes[path] = pending.candidate
			d.forgetPending(path)
		}
	case pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE:
		// Only this attempt was rejected. An earlier attempt may have
		// committed, and a newer snapshot may now occupy the save.
		// Keep the owning input's timestamp across the entire retry window.
		d.scheduleRetry(pending)
	case pb.PushSaveError_PUSH_SAVE_ERROR_GAME_REMOVED:
		game := pending.scan.gameID
		_, ok := d.cfg.Games[game]
		d.invalidateGame(game)
		delete(d.cfg.Games, game)
		d.forgetSave(path)
		d.mu.Unlock()
		if ok {
			d.unwatchGame(ctx, game)
			d.persistEnrollment(ctx)
			d.retireReadiness(ctx, game)
		}
		return
	default:
		delete(d.attempts, pending.id)
		pending.id = ""
		pending.due = time.Time{}
		pending.rejected = true
		pending.problem = "check plugin output and save size"
		if result.Error == pb.PushSaveError_PUSH_SAVE_ERROR_SAVE_REMOVED {
			key := saveKey{canonicalGame(result.GameId), pending.candidate.saveName}
			d.removedSaves[key] = filepath.Base(path.path)
			pending.problem = "save removed on server"
		}
		d.mu.Unlock()
		d.log.WarnContext(
			ctx,
			"save rejected",
			slog.String("game_id", result.GameId),
			slog.String("reason", result.Error.String()),
		)
		return
	}
	d.mu.Unlock()
}

type fileStamp struct {
	device, inode     uint64
	size              int64
	modified, changed time.Time
}

// A directory can skip all member reads only when the exact same names
// have stable stamps. Otherwise the ordinary single read/hash pass wins.
func (d *Daemon) stamps(scan *saveScan, members []string) map[string]fileStamp {
	paths := members
	if !scan.directory {
		paths = []string{""}
	}
	var modified time.Time
	result := make(map[string]fileStamp, len(paths))
	for _, name := range paths {
		info, err := d.fs.Stat(filepath.Join(scan.path, name))
		if err != nil {
			return nil
		}
		if info.ModTime().After(modified) {
			modified = info.ModTime()
		}
		if result == nil {
			continue // Still measure the most recent member time.
		}
		// Virtual filesystems without native identity can still detect a
		// size or time change within the read, but cannot elide a read.
		if info.Sys() == nil {
			result[name] = fileStamp{size: info.Size(), modified: info.ModTime()}
			continue
		}
		stamp, ok := observationStamp(filepath.Join(scan.path, name), info)
		if ok {
			result[name] = stamp
		} else {
			result = nil
		}
	}
	scan.modified, scan.ranked = modified, true
	return result
}

func (d *Daemon) skipRead(scan *saveScan, members []string, quiet bool) bool {
	scan.stamps = d.stamps(scan, members)
	d.mu.RLock()
	defer d.mu.RUnlock()
	// A restored or superseded enrollment can still monitor paths. Wait
	// for its replacement before reading potentially large payloads.
	if d.configPending {
		return true
	}
	if !quiet || !reusableStamps(scan.stamps) {
		return false
	}
	ack := d.confirmedInput(scan)
	return d.current(scan) && ack != nil && d.parseFailures[scan.key()].gameID == "" &&
		maps.Equal(scan.stamps, ack.stamps)
}

// Only associate the digest with metadata stable across the read. Watcher
// bytes are preloaded, so we cannot make that guarantee for those events.
func (d *Daemon) verifyRead(scan *saveScan, members []string) bool {
	if !scan.ranked {
		// Recheck after transient metadata failures. Never choose a winner
		// from an unranked disk read by dequeue order alone.
		d.stamps(scan, members)
		if !scan.ranked {
			d.failedScan(scan)
			return false
		}
	}
	if scan.stamps != nil && !maps.Equal(scan.stamps, d.stamps(scan, members)) {
		d.failedScan(scan)
		return false
	}
	return true
}
