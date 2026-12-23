package prune

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

const (
	// TmpMaxAge is how long a file in the agent's /tmp may go untouched.
	TmpMaxAge = 7 * 24 * time.Hour
	// tmpKeep is the one top-level entry that is never pruned: the agent's
	// DOCKER_CONFIG (registry login).
	tmpKeep = ".docker"
)

// TmpRoot is the directory the daily job prunes: the agent's /tmp, a named
// volume (modulo-agent-tmp) that railpack and mise fill with downloads.
// Tests point it at a temp dir.
var TmpRoot = "/tmp"

// PruneTmp removes files under root not modified since cutoff, then the
// directories that are left empty and equally old. The top-level entry
// ".docker" is skipped entirely, and root itself is never removed. Symlinks
// are removed, never followed. It returns the bytes freed. Only old files go,
// so a running build's fresh files are safe.
func PruneTmp(root string, cutoff time.Time, log *slog.Logger) (freed int64, err error) {
	type dirInfo struct {
		path  string
		mtime time.Time
	}
	var dirs []dirInfo
	walkErr := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == root {
				return err
			}
			log.Warn("tmp prune: skipping unreadable path", "path", path, "err", err)
			return nil
		}
		if path == root {
			return nil
		}
		if rel, rerr := filepath.Rel(root, path); rerr == nil && rel == tmpKeep {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			// Record the age now: removing a child bumps the directory's mtime.
			if info, ierr := d.Info(); ierr == nil {
				dirs = append(dirs, dirInfo{path, info.ModTime()})
			}
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || !info.ModTime().Before(cutoff) {
			return nil
		}
		size := info.Size()
		if rerr := os.Remove(path); rerr != nil {
			log.Warn("tmp prune: cannot remove file", "path", path, "err", rerr)
			return nil
		}
		if info.Mode().IsRegular() {
			freed += size
		}
		return nil
	})
	if walkErr != nil {
		return freed, fmt.Errorf("walk %s: %w", root, walkErr)
	}
	// Deepest first. os.Remove fails on a non-empty directory, which is what we want.
	for i := len(dirs) - 1; i >= 0; i-- {
		if dirs[i].mtime.Before(cutoff) {
			_ = os.Remove(dirs[i].path)
		}
	}
	return freed, nil
}
