package daemon

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path/filepath"
	"slices"
)

type dirUnitMember struct {
	rel  string
	size int64
}

const (
	blockSize         = 512
	trailerSize       = 2 * blockSize
	maxArchiveMembers = (framingLimit - trailerSize) / blockSize
)

var errArchiveSize = errors.New("directory save exceeds input size cap")

// Never let tar serialization grow the planned allocation, even if the
// serializer emits more metadata than it did during preflight.
type archiveBuffer []byte

func (buf *archiveBuffer) Write(data []byte) (int, error) {
	if len(data) > cap(*buf)-len(*buf) {
		return 0, errArchiveSize
	}
	*buf = append(*buf, data...)
	return len(data), nil
}

// Check both budgets before allocating or opening a member. The actual
// shared read must then fill exactly the planned region or fail.
func (d *Daemon) planDirectoryUnitMembers(ctx context.Context, dir string, paths []string) ([]dirUnitMember, error) {
	if len(paths) > maxArchiveMembers {
		return nil, errArchiveSize
	}
	members := make([]dirUnitMember, 0, len(paths))
	var total int64
	rotated := 0
	for _, rel := range paths {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("planning members: %w", err)
		}
		info, err := d.fs.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		if errors.Is(err, fs.ErrNotExist) {
			rotated++
			d.log.DebugContext(ctx, "directory-unit member rotated away")
			continue
		}
		if err != nil {
			return nil, &operationError{"stat directory member", err}
		}
		if !info.Mode().IsRegular() || info.IsDir() {
			continue
		}
		if info.Size() < 0 || info.Size() > dirUnitMemberSizeCap {
			d.log.WarnContext(
				ctx,
				"directory-unit member exceeds size cap",
				slog.String("member", rel),
				slog.Int64("size", info.Size()),
			)
			return nil, errArchiveSize
		}
		total += info.Size()
		if total > dirUnitTotalSizeCap {
			return nil, errArchiveSize
		}
		members = append(members, dirUnitMember{rel, info.Size()})
	}
	if len(paths) > 0 && rotated == len(paths) {
		return nil, fs.ErrNotExist
	}
	if len(paths) > 0 && len(members) == 0 {
		return nil, errors.New("no readable directory members")
	}
	return members, nil
}

func (member dirUnitMember) header() *tar.Header {
	return &tar.Header{Name: member.rel, Mode: dirUnitTarFileMode, Size: member.size}
}

// Include exact header lengths (including PAX records), padding and EOF
// blocks so the buffer never grows while holding a world. WriteHeader
// finishes padding the prior file before we borrow the next free region.
func (d *Daemon) tarFromDirUnitMembers(
	ctx context.Context,
	dir string,
	members []dirUnitMember,
) ([]byte, [32]byte, error) {
	var scratch bytes.Buffer

	framing, payload := trailerSize, 0
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, [32]byte{}, fmt.Errorf("planning archive: %w", err)
		}
		scratch.Reset()
		if err := tar.NewWriter(&scratch).WriteHeader(member.header()); err != nil {
			return nil, [32]byte{}, fmt.Errorf("plan header: %w", err)
		}
		padding := (blockSize - int(member.size)%blockSize) % blockSize
		framing += scratch.Len() + padding
		payload += int(member.size)
		if framing > framingLimit || payload > dirUnitTotalSizeCap {
			return nil, [32]byte{}, errArchiveSize
		}
	}
	buf := make(archiveBuffer, 0, payload+framing)
	tw := tar.NewWriter(&buf)
	hashes := make(map[string][32]byte, len(members))
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return nil, [32]byte{}, fmt.Errorf("building archive: %w", err)
		}
		if err := tw.WriteHeader(member.header()); err != nil {
			return nil, [32]byte{}, fmt.Errorf("write header: %w", err)
		}
		end := len(buf) + int(member.size)
		if end > cap(buf) {
			return nil, [32]byte{}, errArchiveSize
		}
		data := buf[len(buf):end:end]
		path := filepath.Join(dir, filepath.FromSlash(member.rel))
		if err := d.retryRead(
			ctx,
			func() error { return d.fs.ReadSave(ctx, path, data, d.resolvedAllowed) },
		); err != nil {
			return nil, [32]byte{}, &operationError{"read member", err}
		}
		hashes[member.rel] = sha256.Sum256(data)
		if _, err := tw.Write(data); err != nil {
			return nil, [32]byte{}, fmt.Errorf("write member: %w", err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, [32]byte{}, fmt.Errorf("close archive: %w", err)
	}
	return buf, aggregateHash(hashes), nil
}

func (d *Daemon) dispatchDirectoryUnit(ctx context.Context, job fileJob, paths []string) {
	gameID, dir := job.game, job.path
	d.mu.RLock()
	excluded := isExcludedSave(filepath.Base(dir), d.cfg.Games[gameID].ExcludeSaves)
	d.mu.RUnlock()
	if excluded {
		return
	}
	scan := d.beginWork(gameID, dir, true, job.entered)
	defer d.endScan(scan)
	if scan.generation != job.generation {
		return
	}
	if len(paths) == 0 {
		d.mu.Lock()
		if d.current(scan) {
			d.forgetSave(scan.key())
		}
		d.mu.Unlock()
		return
	}
	if len(paths) > maxArchiveMembers {
		d.failedRead(ctx, scan, errArchiveSize)
		return
	}
	if d.skipRead(ctx, scan, paths, job.quiet) {
		return
	}
	if scan.stamps == nil {
		// A sharing failure or unavailable identity cannot establish that
		// the handles all belonged to the same world revision.
		d.failedScan(scan)
		return
	}
	var archive []byte
	var agg [32]byte
	var err error
	if !waitFileIO(ctx, func() { archive, agg, err = d.readDirectoryUnit(ctx, dir, paths) }) {
		return
	}
	if err != nil {
		d.failedRead(ctx, scan, err)
		return
	}
	// Checking only the original names misses a new member created
	// between enumeration and the first stamp. Repeat the same filtered walk
	// before taking the closing stamps.
	current, err := d.jobMembers(ctx, job)
	if err != nil {
		d.failedRead(ctx, scan, err)
		return
	}
	if !slices.Equal(paths, current) {
		d.failedScan(scan)
		return
	}
	if ctx.Err() == nil && d.verifyRead(ctx, scan, paths) && d.prepareInput(scan, agg) {
		d.runScan(ctx, scan, filepath.Base(dir), archive, job.quiet)
	}
}

func (d *Daemon) readDirectoryUnit(ctx context.Context, dir string, paths []string) ([]byte, [32]byte, error) {
	var members []dirUnitMember
	err := d.retryRead(ctx, func() error {
		var planErr error
		members, planErr = d.planDirectoryUnitMembers(ctx, dir, paths)
		if planErr == nil && len(members) != len(paths) {
			return fs.ErrNotExist
		}
		return planErr
	})
	if err != nil {
		return nil, [32]byte{}, err
	}
	return d.tarFromDirUnitMembers(ctx, dir, members)
}
