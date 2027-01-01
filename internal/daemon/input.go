package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

const (
	plainLimit     = 512 << 20
	framingLimit   = 4 << 20
	plainProblem   = "Save exceeds the 512 MiB file limit."
	archiveProblem = "Directory save exceeds 64 MiB per file, 128 MiB total or 4 MiB of tar overhead."
)

var errPlainSize = errors.New("plain save exceeds input size cap")

func (d *Daemon) readPlain(ctx context.Context, path string) ([]byte, error) {
	info, err := d.fs.Stat(path)
	if err != nil {
		return nil, &operationError{"stat save", err}
	}
	if !info.Mode().IsRegular() || info.IsDir() {
		return nil, fs.ErrNotExist
	}
	if info.Size() < 0 || info.Size() > plainLimit {
		return nil, errPlainSize
	}
	if err = ctx.Err(); err != nil {
		return nil, fmt.Errorf("read canceled: %w", err)
	}
	data := make([]byte, info.Size())
	err = d.retryRead(ctx, func() error { return d.fs.ReadSave(ctx, path, data, d.resolvedAllowed) })
	if err != nil {
		return nil, err
	}
	return data, nil
}

// Failure before dispatch must participate in the same retry lifecycle as
// failure during a member read. Only retire a genuinely missing root.
func (d *Daemon) jobFailure(ctx context.Context, job fileJob, err error) {
	scan := d.beginWork(job.game, job.path, job.directory, job.entered)
	defer d.endScan(scan)
	if scan.generation != job.generation {
		return
	}
	if errors.Is(err, fs.ErrNotExist) {
		var statErr error
		if !waitFileIO(ctx, func() { _, statErr = d.fs.Stat(job.path) }) {
			return
		}
		if errors.Is(statErr, fs.ErrNotExist) {
			d.mu.Lock()
			if d.current(scan) {
				d.forgetSave(job.key())
			}
			d.mu.Unlock()
			return
		}
	}
	d.failedRead(ctx, scan, err)
}

func (d *Daemon) failedRead(ctx context.Context, scan *saveScan, err error) {
	if ctx.Err() != nil {
		return
	}
	if problem := inputProblem(err); problem != "" {
		d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_READ)
		if !d.parkSizeFailure(scan, problem) {
			return
		}
	} else {
		d.failedScan(scan)
		d.mu.RLock()
		pending := d.pending[scan.key()]
		current := pending != nil && pending.readRetry == scan
		d.mu.RUnlock()
		if !current {
			return
		}
	}
	d.readFailure(ctx, scan, err)
}

func inputProblem(err error) string {
	switch {
	case errors.Is(err, errPlainSize):
		return plainProblem
	case errors.Is(err, errArchiveSize):
		return archiveProblem
	default:
		return ""
	}
}

// Retire stale attempts without scheduling a retry or dropping the last ACK.
// An edit that fits the limit still goes through normal input verification.
func (d *Daemon) parkSizeFailure(scan *saveScan, problem string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.current(scan) {
		return false
	}
	prior := d.pending[scan.key()]
	if prior != nil && prior.problem == problem && prior.sameInput(scan) && maps.Equal(prior.scan.stamps, scan.stamps) {
		return false
	}
	d.forgetPending(scan.key())
	d.pending[scan.key()] = &pendingSave{scan: scan, problem: problem, rejected: true}
	return true
}

// The change clock must have sub-millisecond precision. A restored mtime
// can be rounded independently and still participates in stamp equality.
func reusableStamps(stamps map[string]fileStamp) bool {
	for _, s := range stamps {
		if s.inode == 0 || s.changed.Nanosecond()%1_000_000 == 0 {
			return false
		}
	}
	return len(stamps) > 0
}
