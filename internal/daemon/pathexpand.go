package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

// knownFolderFallback returns the %USERPROFILE%-relative subfolder for a Known
// Folder pseudo-variable, or "" if the name is not a Known Folder.
func knownFolderFallback(name string) string {
	switch name {
	case "DOCUMENTS":
		return "Documents"
	case "SAVED_GAMES":
		return "Saved Games"
	case "LOCALAPPDATA":
		return "AppData/Local"
	case "LOCALAPPDATA_LOW":
		return "AppData/Local/Low"
	default:
		return ""
	}
}

// expandKnownFolder resolves a Known Folder variable and its fallback,
// returning candidate paths with the remainder appended. Returns nil if
// the variable is not a Known Folder or both resolution and fallback fail.
func expandKnownFolder(varName, remainder string) []string {
	fallbackSuffix := knownFolderFallback(varName)
	if fallbackSuffix == "" {
		return nil
	}

	var candidates []string

	// Primary: resolve via platform Known Folder API.
	if resolved, err := resolveKnownFolder(varName); err == nil && resolved != "" {
		candidates = append(candidates, resolved+remainder)
	}

	// Fallback: %USERPROFILE%/<subfolder> expanded via env var.
	if userProfile := os.Getenv("USERPROFILE"); userProfile != "" {
		fallback := filepath.Join(userProfile, fallbackSuffix) + remainder
		if len(candidates) == 0 || candidates[0] != fallback {
			candidates = append(candidates, fallback)
		}
	}

	return candidates
}

// expandPaths expands a path template and returns one or more candidate paths.
// Known Folder pseudo-variables (%DOCUMENTS%, %SAVED_GAMES%, %LOCALAPPDATA%,
// %LOCALAPPDATA_LOW%) produce two candidates: the platform-resolved path first,
// then the %USERPROFILE%-based fallback. Duplicates are removed.
// Regular %VAR% templates and ~ produce a single candidate.
func expandPaths(template string) []string {
	if template == "" {
		return []string{""}
	}

	// Extract the first %VAR% token if present.
	start := strings.IndexByte(template, '%')
	if start != -1 {
		if end := strings.IndexByte(template[start+1:], '%'); end != -1 {
			end += start + 1
			varName := template[start+1 : end]
			if candidates := expandKnownFolder(varName, template[end+1:]); len(candidates) > 0 {
				return candidates
			}
		}
	}

	return []string{expandPath(template)}
}

// expandPath expands ~ and %VAR% templates in a path string.
// ~ is expanded to the user's home directory.
// %VAR% patterns are expanded to the corresponding environment variable.
func expandPath(template string) string {
	if template == "" {
		return template
	}

	// Expand ~ to home directory.
	if template == "~" || strings.HasPrefix(template, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			if template == "~" {
				return home
			}
			template = home + template[1:]
		}
	}

	// Expand %VAR% patterns.
	result := template
	for {
		start := strings.IndexByte(result, '%')
		if start == -1 {
			break
		}
		end := strings.IndexByte(result[start+1:], '%')
		if end == -1 {
			break
		}
		end += start + 1
		varName := result[start+1 : end]
		if varName == "" {
			break
		}
		result = result[:start] + os.Getenv(varName) + result[end+1:]
	}

	return result
}

// resolveFirstValid tries each candidate from expandPaths and returns the first
// path where at least one resolved directory exists. Falls back to the first
// candidate for error reporting if none exist.
func (d *Daemon) resolveFirstValid(ctx context.Context, template string, excludeDirs []string) (string, bool) {
	candidates := expandPaths(template)
	for _, expanded := range candidates {
		dirs := d.expandGlob(ctx.Err, expanded, excludeDirs, func(error) {})
		for _, dir := range dirs {
			if ctx.Err() != nil {
				return "", false
			}
			info, err := d.fs.Stat(dir)
			if err == nil && info.IsDir() {
				return expanded, true
			}
		}
	}
	// No candidate had a valid directory — return the first for error reporting.
	return candidates[0], false
}

// hasGlobMeta reports whether the path contains any glob metacharacters.
func hasGlobMeta(path string) bool {
	return strings.ContainsAny(path, "*?[")
}

// glob expands glob patterns in a path to concrete directory paths
// using the provided filesystem interface. If the path contains no glob
// metacharacters, it is returned as-is (wrapped in a single-element slice).
//
// Multiple path segments may contain glob characters, expanded left to
// right and anchored to the fixed segments of the template — for example
// "SaveGames/*/*" (a per-account directory containing per-slot save
// directories, as used by directory-unit plugins). Expansion never walks
// outside the segments the template itself declares: each glob segment is
// resolved only against the parent directories already resolved from the
// template, so this stays a bounded expansion of a known shape, not an
// unbounded filesystem walk.
//
// Directories whose names match any entry in excludeDirs (case-insensitive)
// are skipped. Only directories are included in the result. If the glob
// matches nothing at any level, the original pattern is returned so callers
// can report the path in errors.
func (d *Daemon) glob(pattern string, excludeDirs []string) []string {
	return d.globReporting(pattern, excludeDirs, func(error) {})
}

func (d *Daemon) globReporting(pattern string, excludeDirs []string, report func(error)) []string {
	return d.expandGlob(func() error { return nil }, pattern, excludeDirs, report)
}

func (d *Daemon) expandGlob(check func() error, pattern string, excludeDirs []string, report func(error)) []string {
	if !hasGlobMeta(pattern) {
		return []string{pattern}
	}

	// Split into parent directory/directories and the final glob segment.
	parentDir := filepath.Dir(pattern)
	globPart := filepath.Base(pattern)

	var parents []string
	if hasGlobMeta(parentDir) {
		resolvedParents := d.expandGlob(check, parentDir, excludeDirs, report)
		// A single result identical to the unresolved parent means that
		// level failed to resolve — propagate the failure by returning the
		// full original pattern, rather than expanding against a glob.
		if len(resolvedParents) == 1 && resolvedParents[0] == parentDir {
			return []string{pattern}
		}
		parents = resolvedParents
	} else {
		parents = []string{parentDir}
	}

	var matches []string
	for _, parent := range parents {
		if check() != nil {
			return nil
		}
		if !d.saveRootAllowed(parent) {
			report(fs.ErrPermission)
			continue
		}
		matches = append(matches, d.matchGlobSegment(check, parent, globPart, excludeDirs, report)...)
	}

	if len(matches) == 0 {
		return []string{pattern}
	}

	sort.Strings(matches)
	return matches
}

// matchGlobSegment returns the directories directly inside parent whose name
// matches globPart, excluding names in excludeDirs (case-insensitive).
func (d *Daemon) matchGlobSegment(
	check func() error,
	parent, globPart string,
	excludeDirs []string,
	report func(error),
) []string {
	if check() != nil {
		return nil
	}
	entries, err := d.fs.ReadDir(parent)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			report(err)
		}
		return nil
	}

	var matches []string
	for _, entry := range entries {
		if check() != nil {
			return nil
		}
		matched, matchErr := filepath.Match(globPart, entry.Name())
		if matchErr != nil {
			report(matchErr)
			return nil
		}
		if !matched || isExcludedDir(entry.Name(), excludeDirs) {
			continue
		}
		full := filepath.Join(parent, entry.Name())
		if entry.Type()&fs.ModeSymlink != 0 && !d.allowGlobLink(full) {
			report(fs.ErrPermission)
			continue
		}
		// Only include directories.
		info, statErr := d.fs.Stat(full)
		if statErr == nil && info.IsDir() {
			matches = append(matches, full)
		} else if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
			report(statErr)
		}
	}
	return matches
}

// isExcludedDir checks if a directory name matches any entry in the
// exclude list (case-insensitive).
func isExcludedDir(name string, excludeDirs []string) bool {
	for _, excluded := range excludeDirs {
		if strings.EqualFold(name, excluded) {
			return true
		}
	}
	return false
}

// isExcludedSave checks if a save file name matches any entry in the
// exclude list (case-insensitive).
func isExcludedSave(name string, excludeSaves []string) bool {
	for _, excluded := range excludeSaves {
		if strings.EqualFold(name, excluded) {
			return true
		}
	}
	return false
}

func (d *Daemon) allowGlobLink(name string) bool {
	target, err := d.fs.EvalSymlinks(name)
	return err == nil && d.resolvedAllowed(target)
}

// Keep path commands in wire order. A probe must see the filters from a
// preceding configuration, and a rescan must wait for its enrollment.
// Only the loop commits results. A blocked OS call may outlive shutdown.
const maxPathCommands = 64

type pathCommand struct {
	session    uint64
	generation uint64
	update     *pb.ConfigUpdate
	probe      *pb.TestPath
	rescan     *pb.RescanGame
	// Loop-owned. Receipts can overtake a lookup.
	removed map[string]bool
	parked  map[string][]string

	next    map[string]GameConfig
	results map[string]configGameResult
}

func (d *Daemon) queuePath(ctx context.Context, cmd *pathCommand) {
	if cmd.update != nil {
		d.mu.Lock()
		if d.awaitingUnlink {
			d.mu.Unlock()
			return
		}
		cmd.generation = d.enrollmentGeneration
		// SourceLinked may already have released offline edits to the
		// file worker. Block them before starting any path lookup.
		if d.linked && d.prepared != nil {
			d.configQueued = true
		}
		d.mu.Unlock()
	}
	if d.prepared == nil || cmd.rescan != nil && len(d.paths) == 0 {
		d.resolveCommand(ctx, cmd)
		d.commitCommand(ctx, cmd)
		return
	}
	// Share a retry within a run of rescans, never across an enrollment
	// or probe that needs to observe commands in wire order.
	if cmd.rescan != nil {
		for i := len(d.paths) - 1; i >= 0 && d.paths[i].rescan != nil; i-- {
			if d.paths[i].rescan.GameId == cmd.rescan.GameId {
				return
			}
		}
	}
	// Keep receiving receipts and pairing messages at capacity. A further
	// path command would break the bound, so reconnect for a fresh config
	// without issuing out-of-order replies.
	if len(d.paths) >= maxPathCommands {
		d.log.WarnContext(ctx, "path command queue full, reconnecting")
		d.reconnect()
		return
	}
	d.paths = append(d.paths, cmd)
	if len(d.paths) == 1 {
		d.startPath(ctx)
	}
}

// A blocked OS lookup can outlive its socket. Release the entire queue
// immediately and stop the old lookup at its next cancellation check.
func (d *Daemon) retirePaths() {
	if d.cancelPath != nil {
		d.cancelPath()
		d.cancelPath = nil
	}
	d.paths = nil
}

func (d *Daemon) startPath(ctx context.Context) {
	cmd := d.paths[0]
	prepared := d.prepared
	ctx, cancel := context.WithCancel(ctx)
	d.cancelPath = cancel
	go func() {
		defer cancel()
		d.resolveCommand(context.WithValue(ctx, commandSession{}, cmd.session), cmd)
		select {
		case prepared <- func(loop context.Context) { d.finishPath(loop, cmd) }:
		case <-ctx.Done():
		}
	}()
}

func (d *Daemon) resolveCommand(ctx context.Context, cmd *pathCommand) {
	if ctx.Err() != nil || cmd.session != d.socketSession() {
		return
	}
	switch {
	case cmd.update != nil:
		d.mu.RLock()
		retired := cmd.generation != d.enrollmentGeneration
		d.mu.RUnlock()
		if retired {
			return
		}
		cmd.next, cmd.results = d.resolveEnrollment(ctx, cmd.session, cmd.update)
	case cmd.probe != nil:
		d.handleTestPath(ctx, cmd.probe.GameId, cmd.probe.Path)
	}
}

func (d *Daemon) finishPath(ctx context.Context, cmd *pathCommand) {
	if len(d.paths) == 0 || d.paths[0] != cmd {
		return // completion raced retirement
	}
	d.cancelPath = nil
	d.paths[0] = nil
	d.paths = d.paths[1:]
	d.commitCommand(context.WithValue(ctx, commandSession{}, cmd.session), cmd)
	if len(d.paths) > 0 {
		d.startPath(ctx)
	}
}

func (d *Daemon) commitCommand(ctx context.Context, cmd *pathCommand) {
	if ctx.Err() != nil || cmd.session != d.socketSession() {
		return
	}
	if cmd.rescan != nil {
		d.rescanEnrolled(ctx, cmd.session, cmd.rescan.GameId)
	}
	if cmd.next != nil {
		for id := range cmd.removed {
			delete(cmd.next, id)
			cmd.results[id] = configGameResult{Error: "game removed"}
		}
		d.applyConfig(ctx, cmd)
	}
}
