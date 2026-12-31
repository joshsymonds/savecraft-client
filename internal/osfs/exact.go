package osfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
)

// ReadSave validates the actual open file before reading any payload.
// Checking the pathname before open alone leaves a parent replacement race.
func (*OSFS) ReadSave(ctx context.Context, path string, dst []byte, allowed func(string) bool) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("read canceled: %w", err)
	}
	if err := saveFile(path); err != nil {
		return err
	}
	reader, err := openShared(filepath.Clean(path))
	if err != nil {
		return err
	}
	defer reader.Close()
	actual, err := openedPath(reader)
	if err != nil {
		return fmt.Errorf("resolve opened save: %w", err)
	}
	if !allowed(actual) {
		return fs.ErrPermission
	}
	return readExact(ctx, func(data []byte) (int, error) { return readChunk(ctx, reader, data) }, dst)
}

// Bound each transfer and probe one byte for growth. Never parse a prefix.
func readExact(ctx context.Context, read func([]byte) (int, error), dst []byte) error {
	const chunk = 1 << 20
	for len(dst) > 0 {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("read canceled: %w", err)
		}
		n, err := read(dst[:min(len(dst), chunk)])
		dst = dst[n:]
		if err != nil {
			if errors.Is(err, io.EOF) && len(dst) == 0 {
				return nil
			}
			return fmt.Errorf("save read: %w", err)
		}
		if n == 0 {
			return io.ErrNoProgress
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("read canceled: %w", err)
	}
	var extra [1]byte
	n, err := read(extra[:])
	if n != 0 || err == nil {
		return errors.New("save grew during read")
	}
	if !errors.Is(err, io.EOF) {
		return fmt.Errorf("save end: %w", err)
	}
	return nil
}
