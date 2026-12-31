package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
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
	gameID, path string
	directory    bool
	generation   uint64
	input        [32]byte
	retries      int
	parseRetries int
	version      *snapshotVersion
	stamps       map[string]fileStamp
}

// Keep only digests while waiting. The file or directory on disk is the
// durable queue. Retries always read the current save, including edits for
// which we missed the watcher event.
type pendingSave struct {
	scan      *saveScan
	candidate *sectionHashCache
	id        string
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
	identity         *pb.SaveIdentity
	summary          string
	hashes           map[string][32]byte
}

func (d *Daemon) beginScan(gameID, path string, directory bool) *saveScan {
	d.mu.Lock()
	defer d.mu.Unlock()
	scan := &saveScan{gameID: gameID, path: path, directory: directory, generation: d.pluginGenerations[gameID]}
	d.scans[path] = scan
	return scan
}

func (d *Daemon) endScan(scan *saveScan) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.current(scan) {
		delete(d.scans, scan.path)
	}
}

// All state transitions below are protected by d.mu. Never hold it over
// filesystem access, plugin execution or network writes.
func (d *Daemon) current(scan *saveScan) bool {
	return d.scans[scan.path] == scan && d.pluginGenerations[scan.gameID] == scan.generation
}

func (d *Daemon) forgetPending(path string) {
	if pending := d.pending[path]; pending != nil {
		delete(d.attempts, pending.id)
		delete(d.pending, path)
	}
}

func (d *Daemon) forgetSave(path string) {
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
	path := scan.path
	if pending := d.pending[path]; pending != nil {
		return d.replacePending(scan, pending)
	}
	ack := d.lastPushedSectionHashes[path]
	if ack != nil && ack.gameID == scan.gameID && ack.generation == scan.generation &&
		ack.directory == scan.directory && ack.input == input && d.parseFailures[path].gameID == "" {
		ack.stamps = scan.stamps
		return false
	}
	return true
}

// replacePending decides whether to run the guest now or leave a single
// retry scheduled for this path. Caller holds d.mu.
func (d *Daemon) replacePending(scan *saveScan, pending *pendingSave) bool {
	path := scan.path
	same := pending.scan.gameID == scan.gameID && pending.scan.generation == scan.generation &&
		pending.scan.directory == scan.directory && pending.scan.input == scan.input
	if pending.queued && pending.due.After(d.now()) {
		return false
	}
	if same && pending.candidate != nil {
		if pending.id != "" || pending.due.IsZero() || d.now().Before(pending.due) {
			// Only the retry ticker expires an in-flight attempt. Repeated
			// watcher events cannot bypass the timeout and retry budget.
			return false
		}
	}
	// A failed read can leave the pending scan without an input digest.
	// Carry the previous version until versionSnapshot checks the actual
	// recovered bytes and resolved save identity.
	scan.version = pending.scan.version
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
	d.pending[pending.scan.path] = pending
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
	if pending := d.pending[scan.path]; pending != nil {
		scan.parseRetries = pending.scan.parseRetries
		scan.version = pending.scan.version
		scan.retries = pending.scan.retries
		d.forgetPending(scan.path)
		delete(d.lastPushedSectionHashes, scan.path)
	}
	d.scheduleRetry(&pendingSave{scan: scan})
}

// A reconnect (all games) or explicit rescan (one game) starts a new
// retry window. Permanent rejections remain parked for identical inputs.
func (d *Daemon) resetPending(gameID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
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
	current := d.pending[scan.path] == pending && d.pluginGenerations[scan.gameID] == scan.generation
	d.mu.RUnlock()
	if !current {
		return
	}
	if !ok || !cfg.Enabled || isExcludedSave(filepath.Base(scan.path), cfg.ExcludeSaves) {
		d.mu.Lock()
		if d.pending[scan.path] == pending {
			d.forgetSave(scan.path)
		}
		d.mu.Unlock()
		return
	}
	if !scan.directory {
		d.parseAndPush(ctx, scan.gameID, scan.path, filepath.Base(scan.path), nil, true)
		return
	}
	info, found := d.pluginUnitInfo(ctx, scan.gameID)
	if !isDirectoryUnit(info, found) {
		d.mu.Lock()
		if d.pending[scan.path] == pending {
			d.scheduleRetry(pending)
		}
		d.mu.Unlock()
		return
	}
	members := d.directoryUnitMembers(scan.path, info.Members, cfg.ExcludeDirs)
	d.dispatchDirectoryUnit(ctx, scan.gameID, scan.path, members, true)
}

// A missing sections object or a dropped member is not a complete empty
// snapshot. Validate the entire parse before advertising membership.
func buildSnapshot(scan *saveScan, state *GameState) (*sectionHashCache, []*pb.GameSection, error) {
	if state == nil || state.Sections == nil {
		return nil, nil, fmt.Errorf("missing sections in parser result")
	}
	cache := &sectionHashCache{
		gameID:     scan.gameID,
		generation: scan.generation,
		directory:  scan.directory,
		input:      scan.input,
		stamps:     scan.stamps,
		identity:   toProtoIdentity(state.Identity),
		summary:    state.Summary,
		hashes:     make(map[string][32]byte, len(state.Sections)),
	}
	names := slices.Sorted(maps.Keys(state.Sections))
	sections := make([]*pb.GameSection, 0, len(names))
	for _, name := range names {
		section := state.Sections[name]
		var obj map[string]any
		if strings.TrimSpace(name) == "" || json.Unmarshal(section.Data, &obj) != nil || obj == nil {
			return nil, nil, fmt.Errorf("invalid section %q", name)
		}
		data, err := structpb.NewStruct(obj)
		if err != nil {
			return nil, nil, fmt.Errorf("section %q: %w", name, err)
		}
		sec := &pb.GameSection{Name: name, Description: section.Description, Data: data}
		b, err := proto.MarshalOptions{Deterministic: true}.Marshal(sec)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal section %q: %w", name, err)
		}
		cache.hashes[name] = sha256.Sum256(b)
		sections = append(sections, sec)
	}
	return cache, sections, nil
}

// delta only compares with a persisted snapshot for this save identity.
// A metadata or membership change can require a push with no sections.
// Caller holds d.mu.
func (d *Daemon) delta(scan *saveScan, cache *sectionHashCache, sections []*pb.GameSection) ([]*pb.GameSection, bool) {
	prev := d.lastPushedSectionHashes[scan.path]
	changed := sections
	if prev != nil && prev.gameID == scan.gameID && prev.generation == scan.generation &&
		prev.directory == scan.directory && prev.saveName == cache.saveName {
		changed = nil
		for _, s := range sections {
			if h, ok := prev.hashes[s.Name]; !ok || h != cache.hashes[s.Name] {
				changed = append(changed, s)
			}
		}
		if len(changed) == 0 && len(prev.hashes) == len(cache.hashes) &&
			prev.summary == cache.summary && proto.Equal(prev.identity, cache.identity) {
			// Different bytes produced the exact already acknowledged state.
			prev.input = scan.input
			prev.stamps = scan.stamps
			return nil, false
		}
	}

	return changed, true
}

type saveKey struct {
	gameID, saveName string
}

type snapshotVersion struct {
	key       saveKey
	input     [32]byte
	at        time.Time
	ambiguous bool
}

// Workers compare versions at millisecond precision. A fresh edit must
// advance even if the clock stalls. An unchanged replay must keep its age
// so it cannot overwrite an intervening edit from another source.
// Caller holds d.mu. Retry deadlines use the actual clock independently.
func (d *Daemon) versionSnapshot(scan *saveScan, name string, now time.Time) {
	key := saveKey{scan.gameID, name}
	if v := scan.version; v != nil && v.key == key && v.input == scan.input {
		return
	}
	if prev, ok := d.lastSnapshot[key]; ok && now.UnixMilli() <= prev {
		now = time.UnixMilli(prev + 1)
	}
	ms := now.UnixMilli()
	d.lastSnapshot[key] = ms
	scan.version = &snapshotVersion{key: key, input: scan.input, at: now}

	// Legacy ACKs identify only game and millisecond. Mark both versions
	// ambiguous even when one is parked between attempts.
	if last, seen := d.lastMillis[scan.gameID]; !seen || ms > last {
		d.lastMillis[scan.gameID] = ms
		return
	}
	scan.version.ambiguous = true
	for _, other := range d.pending {
		if v := other.scan.version; v != nil && v.key.gameID == scan.gameID && v.at.UnixMilli() == ms {
			v.ambiguous = true
		}
	}
}

func (d *Daemon) pushState(ctx context.Context, scan *saveScan, cache *sectionHashCache, sections []*pb.GameSection) {
	// The local plugin update API may rescan concurrently with the event
	// loop. Serialize the final check and writes in observation order.
	d.pushMu.Lock()
	defer d.pushMu.Unlock()
	d.mu.Lock()
	if !d.current(scan) {
		d.mu.Unlock()
		return
	}
	changed, needed := d.delta(scan, cache, sections)
	if !needed {
		d.mu.Unlock()
		return
	}

	now := d.now()
	d.versionSnapshot(scan, cache.saveName, now)
	pending := &pendingSave{
		scan:      scan,
		candidate: cache,
		id:        rand.Text(),
		due:       now.Add(ackTimeout),
	}
	id := pending.id
	d.pending[scan.path] = pending
	d.attempts[id] = pending
	d.mu.Unlock()

	push := &pb.PushSave{
		Identity:             cache.identity,
		Summary:              cache.summary,
		Sections:             changed,
		ParsedAt:             timestamppb.New(scan.version.at),
		GameId:               scan.gameID,
		FileName:             filepath.Base(scan.path),
		AllSectionNames:      slices.Sorted(maps.Keys(cache.hashes)),
		SectionNamesComplete: proto.Bool(true),
		PushId:               &id,
	}
	msg := &pb.Message{Payload: &pb.Message_PushSave{PushSave: push}}
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err == nil {
		err = d.sendCompressed(data)
	}
	if err != nil {
		d.mu.Lock()
		if d.attempts[id] == pending {
			d.scheduleRetry(pending)
		}
		d.mu.Unlock()
		d.log.WarnContext(ctx, "save write failed", slog.String("error", err.Error()))
	}
}

func (d *Daemon) matchResult(result *pb.PushSaveResult) *pendingSave {
	if result.PushId != nil {
		pending := d.attempts[result.GetPushId()]
		if pending != nil && pending.scan.gameID == result.GameId {
			return pending
		}
		return nil
	}
	if result.Error != pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED || strings.TrimSpace(result.SaveUuid) == "" ||
		result.GameId == "" || !result.SnapshotTimestamp.IsValid() {
		return nil
	}
	for _, pending := range d.attempts {
		if !pending.scan.version.ambiguous && pending.scan.gameID == result.GameId &&
			pending.scan.version.at.UnixMilli() == result.SnapshotTimestamp.AsTime().UnixMilli() {
			return pending
		}
	}
	return nil
}

func (d *Daemon) handlePushSaveResult(ctx context.Context, result *pb.PushSaveResult) {
	d.mu.Lock()
	pending := d.matchResult(result)
	if pending == nil || d.pluginGenerations[result.GameId] != pending.scan.generation {
		d.mu.Unlock()
		return
	}
	path := pending.scan.path
	switch result.Error {
	case pb.PushSaveError_PUSH_SAVE_ERROR_UNSPECIFIED:
		switch {
		case strings.TrimSpace(result.SaveUuid) == "":
			d.scheduleRetry(pending)
		case result.PushId == nil && len(pending.candidate.hashes) == 0:
			// Legacy empty membership means preserve. Park until reconnect
			// so a staged Worker upgrade can confirm the deletion.
			delete(d.attempts, pending.id)
			pending.id = ""
			pending.due = time.Time{}
			d.mu.Unlock()
			d.log.WarnContext(
				ctx,
				"legacy server cannot confirm empty section membership",
				slog.String("game_id", result.GameId),
			)
			return
		default:
			d.lastPushedSectionHashes[path] = pending.candidate
			d.forgetPending(path)
		}
	case pb.PushSaveError_PUSH_SAVE_ERROR_RETRYABLE:
		d.scheduleRetry(pending)
	case pb.PushSaveError_PUSH_SAVE_ERROR_GAME_REMOVED:
		cfg, ok := d.cfg.Games[result.GameId]
		delete(d.cfg.Games, result.GameId)
		d.forgetSave(path)
		d.mu.Unlock()
		if ok {
			d.unwatchGame(ctx, cfg.SavePath)
		}
		return
	default:
		delete(d.attempts, pending.id)
		pending.id = ""
		pending.due = time.Time{}
		pending.rejected = true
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
	result := make(map[string]fileStamp, len(paths))
	for _, name := range paths {
		info, err := d.fs.Stat(filepath.Join(scan.path, name))
		if err != nil {
			return nil
		}
		stamp, ok := stableStamp(info)
		if !ok {
			return nil
		}
		result[name] = stamp
	}
	return result
}

func (d *Daemon) skipRead(scan *saveScan, members []string, quiet bool) bool {
	scan.stamps = d.stamps(scan, members)
	if !quiet || scan.stamps == nil {
		return false
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	ack := d.lastPushedSectionHashes[scan.path]
	return d.current(scan) && d.pending[scan.path] == nil && ack != nil && ack.gameID == scan.gameID &&
		ack.generation == scan.generation && ack.directory == scan.directory &&
		d.parseFailures[scan.path].gameID == "" && maps.Equal(scan.stamps, ack.stamps)
}

// Only associate the digest with metadata stable across the read. Watcher
// bytes are preloaded, so we cannot make that guarantee for those events.
func (d *Daemon) verifyRead(scan *saveScan, members []string) bool {
	if scan.stamps != nil && !maps.Equal(scan.stamps, d.stamps(scan, members)) {
		d.failedScan(scan)
		return false
	}
	return true
}
