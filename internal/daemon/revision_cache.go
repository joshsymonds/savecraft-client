package daemon

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

const revisionCacheFile = "save_revisions.json"

// A restart can reuse an ordering timestamp, never a receipt. Neither the
// account, filenames, player names nor save payloads belong in this cache.
type cachedRevision struct {
	Game        string `json:"game"`
	Digest      string `json:"digest"`
	Millis      int64  `json:"millis"`
	live        bool   // set on claim, never serialized
	sessionOnly bool   // no durable account or storage
}

func revisionSlot(path gamePath) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(path.game+"\x00"+path.path)))
}

func loadRevisions(cfg Config) map[string]cachedRevision {
	if cfg.ConfigDir == "" || cfg.SourceUUID == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, revisionCacheFile)) //#nosec G304 -- fixed cache filename
	var entries map[string]cachedRevision
	if err != nil || json.Unmarshal(data, &entries) != nil {
		return nil
	}
	return entries
}

// Hash the already computed section digests in stable key order. A changed
// parser result or different account must not adopt a previous revision.
func (d *Daemon) revisionDigest(scan *saveScan, cache *sectionHashCache, push *pb.PushSave) string {
	d.mu.RLock()
	user := d.sessionUser
	d.mu.RUnlock()
	identity, err := proto.MarshalOptions{Deterministic: true}.Marshal(push.Identity)
	if err != nil {
		return ""
	}
	data, err := json.Marshal([]any{
		d.cfg.SourceUUID, user, scan.gameID, scan.path, scan.directory, scan.input,
		identity, sha256.Sum256([]byte(push.Summary)), cache.hashes,
	})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// Caller holds d.mu. A live owner always takes precedence over the disk
// record. Keep only outstanding slots in subsequent cache writes.
func (d *Daemon) rememberRevision(scan *saveScan, digest string, millis int64, cold bool) int64 {
	if digest == "" {
		return millis
	}
	slot := revisionSlot(scan.key())
	if prior, ok := d.revisions[slot]; cold && ok && prior.Digest == digest &&
		timestamppb.New(time.UnixMilli(prior.Millis)).IsValid() {
		millis = prior.Millis
	}
	if d.revisions == nil {
		d.revisions = make(map[string]cachedRevision)
	}
	d.revisions[slot] = cachedRevision{
		Game: scan.gameID, Digest: digest, Millis: millis, live: true,
		sessionOnly: d.configDir == "" || d.cfg.SourceUUID == "" || d.sessionUser == "",
	}
	return millis
}

func (d *Daemon) forgetRevision(path gamePath) {
	if len(d.revisions) != 0 {
		delete(d.revisions, revisionSlot(path))
	}
}

// A complete walk can also retire slots that disappeared while offline,
// before this process had a chance to claim them.
func (d *Daemon) pruneRevisions(batch *scanBatch) {
	if len(d.revisions) == 0 {
		return
	}
	absent := make(map[string]bool)
	for slot, record := range d.revisions {
		if !record.live && record.Game == batch.id {
			absent[slot] = true
		}
	}
	if len(absent) == 0 {
		return
	}
	for path := range batch.state.stamps {
		delete(absent, revisionSlot(gamePath{batch.id, path}))
	}
	for slot := range absent {
		delete(d.revisions, slot)
	}
}

// pushMu orders disk replacements before their corresponding socket writes.
// Never hold the daemon lock across serialization or filesystem operations.
func (d *Daemon) persistRevisions() error {
	d.mu.RLock()
	if d.configDir == "" || d.cfg.SourceUUID == "" || d.sessionUser == "" {
		d.mu.RUnlock()
		return nil
	}
	entries := maps.Clone(d.revisions)
	d.mu.RUnlock()
	maps.DeleteFunc(entries, func(_ string, r cachedRevision) bool { return r.sessionOnly })
	data, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("marshal revisions: %w", err)
	}
	return writeCache(d.configDir, revisionCacheFile, data)
}
