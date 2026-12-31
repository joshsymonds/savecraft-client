// Package watcher wraps fsnotify with path-only debounced notifications.
package watcher

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

const maxPendingPaths = 256

const defaultDebounce = 500 * time.Millisecond

// Option configures the FSWatcher.
type Option func(*FSWatcher)

// WithDebounceDuration sets the debounce window for coalescing filesystem events.
func WithDebounceDuration(d time.Duration) Option {
	return func(w *FSWatcher) { w.debounce = d }
}

// FSWatcher watches directories for file changes, coalescing by path.
// Payloads are opened only in the daemon after admission.
type FSWatcher struct {
	inner    *fsnotify.Watcher
	events   chan daemon.FileEvent
	debounce time.Duration

	// addWatch registers a single directory with the underlying watch
	// mechanism. Indirected (defaults to inner.Add) purely for testability:
	// AddDirectoryUnit's partial-failure unwind can only be exercised
	// deterministically by injecting a failure for one directory in a
	// multi-directory walk, which forcing a real inotify watch to fail
	// cannot do reliably.
	addWatch func(dir string) error

	mu     sync.Mutex
	owners map[string]owners
	// Per-root owners currently debouncing and awaiting consumption.
	// True means at least one member changed. False requests a quiet
	// check after losing a subtree that may have been empty.
	changes, ready map[string]map[string]bool
	subtrees       map[string]func(string) bool
	filters        map[string]func(string) bool
	errors         chan error
	registration   sync.Mutex
	timers         map[string]*time.Timer   // path → active debounce timer
	pending        map[string]daemon.FileOp // path → first op in debounce window

	// dirUnits maps a directory-unit root to every directory registered
	// with fsnotify beneath it (including the root itself), populated by
	// AddDirectoryUnit and consumed by its Remove counterpart.
	dirUnits map[string][]string

	// dirUnitExcludes remembers each directory-unit root's excludeDirs, so a
	// subdirectory created dynamically after AddDirectoryUnit (e.g. Players/
	// appearing when a fresh world's first player joins) can be filtered the
	// same way collectDirectoryUnitDirs filtered it at add time.
	dirUnitExcludes map[string][]string

	// dirUnitRootOf maps every watched directory beneath a directory-unit
	// root (including the root) back to that root, so a member file's
	// parent directory can be recognized in O(1) during event handling.
	dirUnitRootOf map[string]string

	// dirUnitTimers holds the pending per-root quiescence timer for a
	// directory unit. It
	// coalesces however many member files changed within the window into
	// one FileEvent for the root, emitted once no further member change
	// arrives within the window.
	dirUnitTimers map[string]*time.Timer

	// dirUnitGenerations counts, per directory-unit root, how many times
	// its quiescence timer has been superseded by a reschedule that arrived
	// after the timer had already fired (Stop returning false — see
	// scheduleDirectoryUnitEvent). fireDirectoryUnitEvent captures the
	// generation in effect when its timer was scheduled and re-checks it
	// after acquiring the lock: a mismatch means a concurrent reschedule
	// raced ahead of this already-fired invocation, so it must not emit a
	// second, stale event for what is now a superseded debounce window.
	dirUnitGenerations map[string]uint64

	done      chan struct{}
	closeOnce sync.Once
}

// New creates an FSWatcher backed by fsnotify.
func New(opts ...Option) (*FSWatcher, error) {
	inner, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create fsnotify watcher: %w", err)
	}

	fsw := &FSWatcher{
		inner:              inner,
		events:             make(chan daemon.FileEvent, 100),
		debounce:           defaultDebounce,
		owners:             make(map[string]owners),
		changes:            make(map[string]map[string]bool),
		ready:              make(map[string]map[string]bool),
		subtrees:           make(map[string]func(string) bool),
		filters:            make(map[string]func(string) bool),
		errors:             make(chan error, 1),
		timers:             make(map[string]*time.Timer),
		pending:            make(map[string]daemon.FileOp),
		dirUnits:           make(map[string][]string),
		dirUnitExcludes:    make(map[string][]string),
		dirUnitRootOf:      make(map[string]string),
		dirUnitTimers:      make(map[string]*time.Timer),
		dirUnitGenerations: make(map[string]uint64),
		done:               make(chan struct{}),
	}

	fsw.addWatch = inner.Add

	for _, opt := range opts {
		opt(fsw)
	}

	go fsw.loop()
	return fsw, nil
}

// Add registers a directory for watching.
func (w *FSWatcher) Add(path string) error {
	w.registration.Lock()
	defer w.registration.Unlock()
	if err := w.addWatch(path); err != nil {
		return fmt.Errorf("watch %s: %w", path, err)
	}
	w.mu.Lock()
	// Record the native watch for rollback without installing an owner filter.
	if _, ok := w.owners[path]; !ok {
		w.owners[path] = nil
	}
	w.mu.Unlock()
	return nil
}

// AddDirectoryUnit recursively watches root and every non-excluded
// subdirectory beneath it (excludeDirs matched case-insensitively by name).
// Unlike Add, a change to any member file beneath root does not produce a
// per-file event. A per-directory debounce coalesces member notifications
// into a single FileEvent addressed to root, emitted once no further
// member change arrives within the window. Plain file-unit watching via Add
// is unaffected.
func (w *FSWatcher) AddDirectoryUnit(root string, excludeDirs []string) error {
	w.registration.Lock()
	defer w.registration.Unlock()
	w.mu.Lock()
	include := w.subtrees[root]
	w.mu.Unlock()
	dirs, err := collectDirectoryUnitDirs(root, excludeDirs, include)
	if err != nil {
		return fmt.Errorf("walk directory unit %s: %w", root, err)
	}

	if addErr := w.addDirectories(dirs); addErr != nil {
		return addErr
	}

	w.mu.Lock()
	w.releaseDroppedDirUnitDirs(root, dirs)
	w.dirUnits[root] = dirs
	w.dirUnitExcludes[root] = excludeDirs
	for _, dir := range dirs {
		w.dirUnitRootOf[dir] = root
	}
	w.mu.Unlock()
	return nil
}

// releaseDroppedDirUnitDirs reconciles root's previous membership against
// its freshly walked dirs on a re-add (e.g. a rescan): a re-add must not
// leave stale dirUnitRootOf entries for directories that were part of a
// previous membership but are no longer under this root, and must release
// the underlying fsnotify watch for each dropped directory too — otherwise
// it stays watched forever with no bookkeeping entry left to ever Remove it
// through (a real watch-descriptor leak, not just stale metadata). w.mu must
// be held by the caller.
func (w *FSWatcher) releaseDroppedDirUnitDirs(root string, dirs []string) {
	prevDirs, ok := w.dirUnits[root]
	if !ok {
		return
	}
	newSet := make(map[string]bool, len(dirs))
	for _, dir := range dirs {
		newSet[dir] = true
	}
	for _, dir := range prevDirs {
		// Bookkeeping is cleared unconditionally, before the removal
		// attempt below: if the on-disk directory itself was removed,
		// fsnotify already dropped the watch and Remove predictably errors,
		// but a later legitimate re-add under the same path must not be
		// silently treated as "already watched" either way.
		delete(w.dirUnitRootOf, dir)
		if newSet[dir] {
			continue
		}
		if removeErr := w.inner.Remove(dir); removeErr != nil {
			continue // best-effort unwind of an already-failing call; nothing actionable
		}
	}
}

// collectDirectoryUnitDirs walks root and returns it plus every
// non-excluded subdirectory beneath it.
func collectDirectoryUnitDirs(root string, excludeDirs []string, include func(string) bool) ([]string, error) {
	var dirs []string
	var walk func(path string) error
	walk = func(path string) error {
		dirs = append(dirs, path)
		entries, err := os.ReadDir(path)
		if err != nil {
			return fmt.Errorf("read dir %s: %w", path, err)
		}
		for _, entry := range entries {
			if !entry.IsDir() || isDirUnitExcluded(entry.Name(), excludeDirs) {
				continue
			}
			child := filepath.Join(path, entry.Name())
			if include != nil && !include(child) {
				continue
			}
			if walkErr := walk(child); walkErr != nil {
				return walkErr
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	return dirs, nil
}

// isDirUnitExcluded reports whether name matches any entry in excludeDirs
// (case-insensitive), mirroring the daemon's exclude-dir semantics.
func isDirUnitExcluded(name string, excludeDirs []string) bool {
	for _, excluded := range excludeDirs {
		if strings.EqualFold(name, excluded) {
			return true
		}
	}
	return false
}

// Remove stops watching a directory and clears associated state. For a path registered via AddDirectoryUnit, every recursively
// added subdirectory is unwatched too.
func (w *FSWatcher) Remove(path string) error {
	w.registration.Lock()
	defer w.registration.Unlock()
	w.mu.Lock()
	delete(w.owners, path)
	delete(w.filters, path)
	delete(w.subtrees, path)
	dirs, isDirUnit := w.dirUnits[path]
	dirs = slices.Clone(dirs)
	w.mu.Unlock()
	if isDirUnit {
		return w.removeDirectoryUnit(path, dirs)
	}

	if err := w.inner.Remove(path); err != nil {
		return fmt.Errorf("unwatch %s: %w", path, err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	for filePath, timer := range w.timers {
		if filepath.Dir(filePath) == path || filePath == path {
			timer.Stop()
			delete(w.timers, filePath)
			delete(w.pending, filePath)
		}
	}

	return nil
}

// removeDirectoryUnit unwatches every subdirectory previously registered by
// AddDirectoryUnit for root and clears its per-directory quiescence timer
// and the per-file dedup state of every member beneath it.
func (w *FSWatcher) removeDirectoryUnit(root string, dirs []string) error {
	var firstErr error
	for _, dir := range dirs {
		if err := w.inner.Remove(dir); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("unwatch %s: %w", dir, err)
		}
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	w.cancelDirectoryLocked(root)
	delete(w.dirUnits, root)
	delete(w.dirUnitExcludes, root)
	for _, dir := range dirs {
		delete(w.dirUnitRootOf, dir)
	}
	for filePath, timer := range w.timers {
		if pathUnderAnyDir(filePath, dirs) {
			timer.Stop()
			delete(w.timers, filePath)
			delete(w.pending, filePath)
		}
	}

	if firstErr != nil {
		return firstErr
	}
	return nil
}

func (w *FSWatcher) cancelDirectoryLocked(root string) {
	if t := w.dirUnitTimers[root]; t != nil {
		t.Stop()
		delete(w.dirUnitTimers, root)
	}
	delete(w.dirUnitGenerations, root)
	delete(w.changes, root)
	delete(w.ready, root)
}

func pathUnderAnyDir(filePath string, dirs []string) bool {
	for _, dir := range dirs {
		if filepath.Dir(filePath) == dir || filePath == dir {
			return true
		}
	}
	return false
}

// Events returns the channel of debounced, deduplicated file events.
func (w *FSWatcher) Events() <-chan daemon.FileEvent { return w.events }

// Close stops the watcher and releases resources.
func (w *FSWatcher) Close() error {
	var err error
	w.closeOnce.Do(func() {
		close(w.done)
		err = w.inner.Close()

		w.mu.Lock()
		for _, t := range w.timers {
			t.Stop()
		}
		for _, t := range w.dirUnitTimers {
			t.Stop()
		}
		w.mu.Unlock()
	})
	if err != nil {
		return fmt.Errorf("close fsnotify watcher: %w", err)
	}
	return nil
}

func (w *FSWatcher) loop() {
	for {
		select {
		case <-w.done:
			return
		case ev, ok := <-w.inner.Events:
			if !ok {
				return
			}
			w.handleFSEvent(ev)
		case err, ok := <-w.inner.Errors:
			if !ok {
				return
			}
			w.report(err)
		}
	}
}

func (w *FSWatcher) handleFSEvent(ev fsnotify.Event) {
	if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
		w.handleRemove(ev.Name)
		return
	}

	if !ev.Has(fsnotify.Create) && !ev.Has(fsnotify.Write) {
		return
	}

	if ev.Has(fsnotify.Create) && w.handleDirUnitSubdirCreate(ev.Name) {
		return
	}

	op := daemon.FileModify
	if ev.Has(fsnotify.Create) {
		op = daemon.FileCreate
	}
	w.scheduleFileDebounce(ev.Name, op)
}

// SetSubtreeFilter limits registration and dynamic attachment to directories
// that can contain at least one eligible member.
func (w *FSWatcher) SetSubtreeFilter(root string, include func(string) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if include == nil {
		delete(w.subtrees, root)
	} else {
		w.subtrees[root] = include
	}
}

// SetFilter installs an immutable name predicate before registering a root.
// Dynamic subdirectories are still attached even when their names do not
// match a member glob.
func (w *FSWatcher) SetFilter(root string, allow func(string) bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if allow == nil {
		delete(w.filters, root)
	} else {
		w.filters[root] = allow
	}
}

// Errors is a level-triggered request to reconcile every enrolled game.
// One pending signal covers any number of dropped events.
func (w *FSWatcher) Errors() <-chan error { return w.errors }
func (w *FSWatcher) report(err error) {
	select {
	case w.errors <- err:
	default:
	}
}

func (w *FSWatcher) emit(ev daemon.FileEvent) bool {
	select {
	case <-w.done:
		return false
	default:
	}
	select {
	case w.events <- ev:
		return true
	default:
		w.report(fsnotify.ErrEventOverflow)
		return false
	}
}

func (w *FSWatcher) scheduleFileDebounce(path string, op daemon.FileOp) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.admitLocked(path, false) {
		return
	}
	if timer := w.timers[path]; timer != nil {
		if timer.Stop() {
			timer.Reset(w.debounce)
			return
		}
	} else if len(w.timers)+len(w.dirUnitTimers) >= maxPendingPaths {
		w.report(fsnotify.ErrEventOverflow)
		return
	}
	if _, ok := w.pending[path]; !ok {
		w.pending[path] = op
	}
	var timer *time.Timer
	timer = time.AfterFunc(w.debounce, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.timers[path] != timer {
			return
		}
		pendingOp := w.pending[path]
		delete(w.pending, path)
		delete(w.timers, path)
		w.emit(daemon.FileEvent{Path: path, Op: pendingOp})
	})
	w.timers[path] = timer
}

// handleDirUnitSubdirCreate checks whether a Create event names a new
// subdirectory appearing under an already-registered directory-unit root
// (e.g. Players/ appearing when a fresh world's first player joins, well
// after AddDirectoryUnit's one-shot walk). If so, it attaches watches to the
// new directory and any children already present beneath it, extends the
// unit's dirUnits/dirUnitRootOf bookkeeping to match, and replays any file
// already sitting under the new directory through the normal per-file
// debounce path (see scheduleFileDebounce) so it still reaches the root's
// quiescence event despite having landed before its own watch could attach.
// It reports false for anything else (a plain file create, or a directory
// outside any directory unit), leaving the caller to fall back to normal
// per-file handling.
func (w *FSWatcher) handleDirUnitSubdirCreate(path string) bool {
	info, statErr := os.Lstat(path)
	if statErr != nil || !info.IsDir() {
		return false
	}

	w.registration.Lock()
	defer w.registration.Unlock()
	w.mu.Lock()
	root, isMember := w.dirUnitRootOf[filepath.Dir(path)]
	if !isMember {
		w.mu.Unlock()
		return true
	}
	// A duplicate Create for a subdirectory already registered under this
	// unit (e.g. a redundant fsnotify event, or a Create arriving for a
	// directory a parent's own walk already picked up) must not add a
	// second dirUnits/dirUnitRootOf entry for it.
	if _, alreadyWatched := w.dirUnitRootOf[path]; alreadyWatched {
		w.mu.Unlock()
		return true
	}
	include := w.subtrees[root]
	excludeDirs := w.dirUnitExcludes[root]
	w.mu.Unlock()

	if isDirUnitExcluded(filepath.Base(path), excludeDirs) || include != nil && !include(path) {
		return true
	}

	dirs, err := collectDirectoryUnitDirs(path, excludeDirs, include)
	if err != nil {
		w.report(err)
		return true
	}

	if err = w.addDirectories(dirs); err != nil {
		w.report(err)
		return true
	}

	w.mu.Lock()
	w.dirUnits[root] = append(w.dirUnits[root], dirs...)
	for _, dir := range dirs {
		w.dirUnitRootOf[dir] = root
	}
	w.mu.Unlock()

	w.replayDirUnitFiles(dirs)
	return true
}

// Replay files that may have arrived before the watches attached. Use the
// same debounce as live creates so overlapping events reset the same timer.
func (w *FSWatcher) replayDirUnitFiles(dirs []string) {
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			w.report(err)
			continue
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() {
				w.scheduleFileDebounce(filepath.Join(dir, entry.Name()), daemon.FileCreate)
			}
		}
	}
}

func (w *FSWatcher) handleRemove(path string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if t := w.timers[path]; t != nil {
		t.Stop()
		delete(w.timers, path)
		delete(w.pending, path)
	}

	if owner, ok := w.dirUnitRootOf[path]; ok {
		// A subtree rename may not generate individual member removals.
		w.dirUnits[owner] = slices.DeleteFunc(w.dirUnits[owner], func(d string) bool {
			if d == path || strings.HasPrefix(d, path+string(filepath.Separator)) {
				delete(w.dirUnitRootOf, d)
				return true
			}
			return false
		})
		if owner != path {
			w.admitLocked(path, true)
			return
		}
	}
	if !w.admitLocked(path, false) {
		return
	}
	w.emit(daemon.FileEvent{Path: path, Op: daemon.FileRemove})
}

// scheduleDirectoryUnitEvent (re)starts the per-root quiescence timer for a
// directory unit. When it eventually fires with no further reset, a single
// FileEvent addressed to root is emitted.
//
// Timer.Stop's return value distinguishes the two cases that matter here:
// if it reports the timer was stopped before firing, resetting the same
// timer is enough (the installed closure's captured generation is still
// current). If the timer had already fired — Stop returns false, and that
// invocation may already be blocked acquiring w.mu inside
// fireDirectoryUnitEvent — resetting the same timer cannot un-fire it, and
// simply reusing it would let that in-flight call also emit once its
// Reset-extended deadline elapses, producing two events for what should be
// one coalesced write. Bumping the generation and installing a fresh timer
// instead means the in-flight call's captured generation will mismatch
// against fireDirectoryUnitEvent's check once it gets the lock, so it exits
// without emitting.
func (w *FSWatcher) scheduleDirectoryUnitEvent(root string) {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.scheduleRootLocked(root)
}
func (w *FSWatcher) scheduleRootLocked(root string) {
	if _, ok := w.dirUnitTimers[root]; !ok && len(w.timers)+len(w.dirUnitTimers) >= maxPendingPaths {
		delete(w.changes, root)
		w.report(fsnotify.ErrEventOverflow)
		return
	}
	if t, ok := w.dirUnitTimers[root]; ok {
		if t.Stop() {
			t.Reset(w.debounce)
			return
		}
	}
	w.dirUnitGenerations[root]++
	gen := w.dirUnitGenerations[root]
	w.dirUnitTimers[root] = time.AfterFunc(w.debounce, func() {
		w.fireDirectoryUnitEvent(root, gen)
	})
}

// fireDirectoryUnitEvent emits root's coalesced event, unless gen (the
// generation captured when this timer was scheduled) has been superseded by
// a later reschedule — see scheduleDirectoryUnitEvent.
func (w *FSWatcher) fireDirectoryUnitEvent(root string, gen uint64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.dirUnitGenerations[root] != gen {
		return
	}
	delete(w.dirUnitTimers, root)
	if changes := w.changes[root]; changes != nil {
		delete(w.changes, root)
		if len(changes) == 0 {
			return
		}
		if ready := w.ready[root]; ready != nil {
			for id, edit := range changes {
				ready[id] = ready[id] || edit
			}
			return
		}
		w.ready[root] = changes
	}

	if !w.emit(daemon.FileEvent{Path: root, Op: daemon.FileModify}) {
		delete(w.ready, root)
	}
}
