package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/joshsymonds/savecraft-client/internal/osfs"
)

// A successful dispatch includes three gzip messages and protobuf initialization.
// Allow 4 MiB over the archive for that fixed cost. Run each case in a separate test process for comparable Linux peak RSS.
func TestArchiveBudget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sizes  []int64
		budget uint64
	}{
		{"oversize", []int64{dirUnitMemberSizeCap + 1, 16}, 4 << 20},
		{"near", []int64{dirUnitMemberSizeCap, dirUnitMemberSizeCap - 1}, dirUnitTotalSizeCap + 4<<20},
		{"aggregate", []int64{dirUnitMemberSizeCap, dirUnitMemberSizeCap, 1}, 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			names := make([]string, 0, len(tc.sizes))
			for i, size := range tc.sizes {
				name := string(rune('A'+i)) + ".sav"
				names = append(names, name)
				path := filepath.Join(dir, name)
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(path, size); err != nil {
					t.Fatal(err)
				}
			}
			runner := d2rRunner()
			d := New(d2rConfig(), osfs.New(), newFakeWatcher(), runner, newFakeWSClient(), nil, nil, testLogger())
			d.allowedSaveRoots = []string{dir}
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			d.dispatchDirectoryUnit(t.Context(), fileJob{game: "d2r", path: dir}, names)
			runtime.ReadMemStats(&after)
			allocated := after.TotalAlloc - before.TotalAlloc
			t.Logf("allocated=%d heap=%d", allocated, after.HeapAlloc)
			logPeakRSS(t)
			if allocated > tc.budget {
				t.Errorf("allocated %d, budget %d", allocated, tc.budget)
			}
			if tc.name != "near" {
				if len(runner.calls) != 0 {
					t.Fatal("parsed incomplete or over-limit snapshot")
				}
			} else if len(runner.calls) != 1 {
				t.Fatal("missing archive")
			}
		})
	}
}

func logPeakRSS(tb testing.TB) {
	tb.Helper()
	if status, err := os.ReadFile("/proc/self/status"); err == nil {
		for line := range strings.SplitSeq(string(status), "\n") {
			if strings.HasPrefix(line, "VmHWM:") {
				tb.Log(line)
			}
		}
	}
}

// Keep the full 512 MiB allocation out of ordinary and race test runs.
func BenchmarkPlainBoundary(b *testing.B) {
	const limit = 512 << 20
	dir := b.TempDir()
	path := filepath.Join(dir, "hero.d2s")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		b.Fatal(err)
	}
	d := New(d2rConfig(), osfs.New(), newFakeWatcher(), d2rRunner(), newFakeWSClient(), nil, nil, testLogger())
	d.allowedSaveRoots = []string{dir}
	if err := os.Truncate(path, limit+1); err != nil {
		b.Fatal(err)
	}
	if _, err := d.readPlain(b.Context(), path); !errors.Is(err, errPlainSize) {
		b.Fatalf("over limit: %v", err)
	}
	if err := os.Truncate(path, limit); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		data, err := d.readPlain(b.Context(), path)
		if err != nil || len(data) != limit || cap(data) != limit {
			b.Fatalf("exact limit: len=%d cap=%d err=%v", len(data), cap(data), err)
		}
	}
	logPeakRSS(b)
}

// Two full members leave room for framing. Enough additional empty
// members exhaust that allowance without increasing aggregate file bytes.
func TestArchiveFramingBudget(t *testing.T) {
	const empty = (4 << 20) / blockSize
	members := make([]dirUnitMember, 2, 2+empty)
	members[0] = dirUnitMember{"A", dirUnitMemberSizeCap}
	members[1] = dirUnitMember{"B", dirUnitMemberSizeCap}
	for i := range empty {
		members = append(members, dirUnitMember{rel: fmt.Sprintf("Players/%d.sav", i)})
	}
	files := &fakeFS{}
	d := New(Config{}, files, newFakeWatcher(), &fakeRunner{}, newFakeWSClient(), nil, nil, testLogger())
	_, _, err := d.tarFromDirUnitMembers(t.Context(), "/saves/unit", members)
	if !errors.Is(err, errArchiveSize) || files.readFileCount != 0 {
		t.Fatalf("framing overrun: reads=%d error=%v", files.readFileCount, err)
	}
}

func TestArchiveSmallMembers(t *testing.T) {
	// Exactly 4 MiB of short headers and EOF blocks, without any payload.
	const count = (4<<20 - trailerSize) / blockSize
	members := make([]dirUnitMember, count)
	files := &fakeFS{files: map[string][]byte{}}
	for i := range members {
		name := fmt.Sprintf("Players/%d.sav", i)
		members[i].rel = name
		files.files[filepath.Join("unit", name)] = nil
	}
	d := New(Config{}, files, newFakeWatcher(), &fakeRunner{}, newFakeWSClient(), nil, nil, testLogger())
	data, _, err := d.tarFromDirUnitMembers(t.Context(), "unit", members)
	if err != nil || len(data) != 4<<20 {
		t.Fatalf("exact framing boundary: size=%d error=%v", len(data), err)
	}
	for _, last := range []dirUnitMember{
		{rel: "padding.sav", size: 511},          // one byte of padding over budget
		{rel: strings.Repeat("a", 110) + ".sav"}, // extended header
	} {
		members[count-1] = last
		files.readFileCount = 0
		_, _, err = d.tarFromDirUnitMembers(t.Context(), "unit", members)
		if !errors.Is(err, errArchiveSize) || files.readFileCount != 0 {
			t.Errorf("%s: reads=%d error=%v", last.rel, files.readFileCount, err)
		}
	}
}
