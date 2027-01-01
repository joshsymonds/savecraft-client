package daemon

import (
	"context"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
)

// Admission treats each list as a set. Only pattern matching is case sensitive.
func sameFilters(a, b GameConfig) bool {
	return equalSet(a.FileExtensions, b.FileExtensions, strings.EqualFold) &&
		equalSet(a.ExcludeDirs, b.ExcludeDirs, strings.EqualFold) &&
		equalSet(a.ExcludeSaves, b.ExcludeSaves, strings.EqualFold) &&
		equalSet(a.FilePatterns, b.FilePatterns, func(x, y string) bool { return x == y })
}

func equalSet(first, second []string, equal func(string, string) bool) bool {
	// Sweeps share the immutable lists. Repeated updates usually copy them in order.
	if len(first) == len(second) && (len(first) == 0 || &first[0] == &second[0]) {
		return true
	}
	if slices.EqualFunc(first, second, equal) {
		return true
	}
	contains := func(left, right []string) bool {
		for _, x := range left {
			if !slices.ContainsFunc(right, func(y string) bool { return equal(x, y) }) {
				return false
			}
		}
		return true
	}
	return contains(first, second) && contains(second, first)
}

// A separator can be literal, escaped, or matched by a character class.
// Let path.Match validate each possible prefix, including the separator,
// so a slash inside a class never splits a pattern.
func memberSubtree(rel string, patterns []string) bool {
	if len(patterns) == 0 {
		return true
	}
	prefix := rel + "/"
	for _, pattern := range patterns {
		for i, c := range pattern {
			if (c == '/' || c == ']') && i+1 < len(pattern) {
				if ok, err := path.Match(pattern[:i+1], prefix); err == nil && ok {
					return true
				}
			}
		}
	}
	return false
}

// WatchFilter is one owner's immutable admission policy. A nil Subtree
// denotes a plain file owner. Directory owners admit only their own members.
type WatchFilter struct {
	Allow   func(string) bool
	Subtree func(string) bool
}

type ownerWatcher interface {
	AddOwner(root, id string, filter WatchFilter) error
	ForgetOwner(root, id string)
	TakeDirectoryChanges(root string) map[string]bool
}

func (d *Daemon) watchFilter(root string, cfg GameConfig, info pluginmgr.PluginInfo) WatchFilter {
	if info.Unit != unitDirectory {
		return WatchFilter{Allow: func(name string) bool { return d.admits(cfg, filepath.Base(name)) }}
	}
	// A different owner may have admitted a whole excluded branch.
	// Check every component against this owner's exclusions.
	allowed := func(dir string) bool {
		if dir == "." {
			return true
		}
		for part := range strings.SplitSeq(dir, "/") {
			if isExcludedDir(part, cfg.ExcludeDirs) {
				return false
			}
		}
		return true
	}
	return WatchFilter{
		Allow: func(name string) bool {
			rel, err := filepath.Rel(root, name)
			if err != nil || !filepath.IsLocal(rel) {
				return false
			}
			rel = filepath.ToSlash(rel)
			return matchesMember(rel, info.Members) && allowed(path.Dir(rel))
		},
		Subtree: func(dir string) bool {
			rel, err := filepath.Rel(root, dir)
			return err == nil && filepath.IsLocal(rel) && allowed(filepath.ToSlash(rel)) &&
				memberSubtree(filepath.ToSlash(rel), info.Members)
		},
	}
}

func (d *Daemon) register(root, id string, cfg GameConfig, info pluginmgr.PluginInfo) error {
	var err error
	if w, ok := d.watcher.(ownerWatcher); ok {
		err = w.AddOwner(root, id, d.watchFilter(root, cfg, info))
	} else if info.Unit == unitDirectory {
		err = d.watcher.AddDirectoryUnit(root, cfg.ExcludeDirs)
	} else {
		err = d.watcher.Add(root)
	}
	if err != nil {
		return &operationError{"register watch", err}
	}
	return nil
}

// releaseWatch reports whether the native watch is now unused. Caller holds d.mu.
func (d *Daemon) releaseWatch(root, id string) bool {
	owners := d.watchedDirs[root]
	delete(owners, id)
	if w, ok := d.watcher.(ownerWatcher); ok {
		w.ForgetOwner(root, id)
	}
	if len(owners) != 0 {
		return false
	}
	delete(d.watchedDirs, root)
	return true
}

func (d *Daemon) detach(ctx context.Context, root, id string) {
	d.mu.Lock()
	last := d.releaseWatch(root, id)
	d.mu.Unlock()
	if last {
		d.dropWatch(ctx, root)
	}
}

func (d *Daemon) unwatchGame(ctx context.Context, id string) {
	d.lockDelivery()
	delete(d.monitoring, id)
	d.invalidateGame(id)
	queue := d.sweeps
	if queue != nil {
		delete(queue.requests, id)
		delete(queue.initial, id)
	}
	var roots []string
	for root, owners := range d.watchedDirs {
		if !owners[id] || !d.releaseWatch(root, id) {
			continue
		}
		if queue == nil {
			roots = append(roots, root)
		} else {
			queue.orphaned[root] = true
			queue.signal()
		}
	}
	d.mu.Unlock()
	for _, root := range roots {
		d.dropWatch(ctx, root)
	}
}
