package watcher

import (
	"maps"
	"path/filepath"

	"github.com/joshsymonds/savecraft-client/internal/daemon"
)

type owners map[string]daemon.WatchFilter

// Keep paths and native error text out of diagnostics without losing the cause.
type watchError struct{ cause error }

func (e *watchError) Error() string { return "watch directory" }
func (e *watchError) Unwrap() error { return e.cause }

func (o owners) includes(dir string) bool {
	for _, f := range o {
		if f.Subtree != nil && f.Subtree(dir) {
			return true
		}
	}
	return false
}

// AddOwner refreshes only this owner's watches. An inaccessible branch
// belonging to another game must not prevent registration. Publish the
// new predicates only after all native additions succeed.
func (w *FSWatcher) AddOwner(root, id string, filter daemon.WatchFilter) error {
	w.registration.Lock()
	defer w.registration.Unlock()
	dirs := []string{root}
	if filter.Subtree != nil {
		var err error
		dirs, err = collectDirectoryUnitDirs(root, nil, filter.Subtree)
		if err != nil {
			return err
		}
	}
	if err := w.addDirectories(dirs); err != nil {
		return err
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	next := maps.Clone(w.owners[root])
	if next == nil {
		next = owners{}
	}
	next[id] = filter
	w.owners[root] = next
	// Keep the parts of other owners' trees outside this fresh walk.
	if len(next) > 1 {
		for _, dir := range w.dirUnits[root] {
			if dir != root && (filter.Subtree == nil || !filter.Subtree(dir)) && next.includes(dir) {
				dirs = append(dirs, dir)
			}
		}
	}
	w.releaseDroppedDirUnitDirs(root, dirs)
	for _, f := range next {
		if f.Subtree != nil {
			w.subtrees[root] = next.includes
			w.dirUnits[root] = dirs
			for _, dir := range dirs {
				w.dirUnitRootOf[dir] = root
			}
			return nil
		}
	}
	delete(w.subtrees, root)
	delete(w.dirUnits, root)
	w.cancelDirectoryLocked(root)
	return nil
}

// ForgetOwner revokes admission immediately. The next registration prunes
// unused native branches, or Remove will release the entire root.
func (w *FSWatcher) ForgetOwner(root, id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	next := maps.Clone(w.owners[root])
	delete(next, id)
	w.owners[root] = next
	w.subtrees[root] = next.includes
	delete(w.changes[root], id)
	delete(w.ready[root], id)
}

// addDirectories is serialized by registration. A repeated native Add
// refreshes the same watch, so rollback must remove only new paths.
func (w *FSWatcher) addDirectories(dirs []string) error {
	for i, dir := range dirs {
		if err := w.addWatch(dir); err != nil {
			w.rollback(dirs[:i])
			return &watchError{err}
		}
	}
	return nil
}

func (w *FSWatcher) rollback(added []string) {
	for _, dir := range added {
		w.mu.Lock()
		_, plain := w.owners[dir]
		_, member := w.dirUnitRootOf[dir]
		w.mu.Unlock()
		if plain || member {
			continue
		}
		if err := w.inner.Remove(dir); err != nil {
			continue // best effort after a failed Add
		}
	}
}

// admitLocked schedules matching directory owners and independently
// reports whether a plain file event is needed.
func (w *FSWatcher) admitLocked(path string, subtree bool) bool {
	parent := filepath.Dir(path)
	root, member := w.dirUnitRootOf[parent]
	if member {
		w.routeDirectoryOwnersLocked(root, path, subtree)
	}
	// A watched subtree can also be a separate plain game's root.
	if subtree {
		return false
	}
	if w.owners[parent] == nil {
		return !member
	}
	for _, f := range w.owners[parent] {
		if f.Subtree == nil && f.Allow(path) {
			return true
		}
	}
	return false
}

func (w *FSWatcher) routeDirectoryOwnersLocked(root, path string, subtree bool) {
	if w.owners[root] == nil {
		w.scheduleRootLocked(root)
		return
	}
	matched := false
	for id, f := range w.owners[root] {
		if f.Subtree == nil {
			continue
		}
		if subtree && !f.Subtree(path) || !subtree && !f.Allow(path) {
			continue
		}
		matched = true
		if w.changes[root] == nil {
			w.changes[root] = map[string]bool{}
		}
		// A real member edit always wins over a metadata-only recheck.
		w.changes[root][id] = w.changes[root][id] || !subtree
	}
	if matched {
		w.scheduleRootLocked(root)
	}
}

// TakeDirectoryChanges consumes the owners covered by a root notification.
// If the consumer stalled, a single check covers all completed windows.
func (w *FSWatcher) TakeDirectoryChanges(root string) map[string]bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	ready := w.ready[root]
	delete(w.ready, root)
	return ready
}
