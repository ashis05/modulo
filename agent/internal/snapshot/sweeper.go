package snapshot

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/contracts"
)

// tmpMaxAge is how long a *.tmp file may live: a dump is killed long before this.
const tmpMaxAge = time.Hour

// sweepEvery is the sweeper's period.
const sweepEvery = 15 * time.Minute

// Recover runs once at agent start, before the worker takes jobs: nothing is
// running yet, so every snapshot still 'writing' belongs to a dead process. They
// are failed and their temp files removed.
func Recover(ctx context.Context, d deps.Deps) {
	if d.Q == nil || d.Config.SnapshotDir == "" {
		return
	}
	m := New(d)
	mu.Lock()
	defer mu.Unlock()
	if _, err := d.Q.FailAllWritingSnapshots(ctx); err != nil && ctx.Err() == nil {
		m.log.Warn("snapshot recovery failed", "step", "rows")
	}
	m.removeTmp(0)
}

// StartSweeper runs until ctx ends: at start and every 15 minutes it removes temp
// files older than an hour, files that have no row, and marks rows that have no
// file as pruned.
func StartSweeper(ctx context.Context, d deps.Deps) {
	if d.Q == nil {
		return
	}
	m := New(d)
	pass := func() {
		SweepStaleActions(ctx, d)
		if d.Config.SnapshotDir != "" {
			m.Sweep(ctx)
		}
	}
	pass()
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}

// staleActionAge is how long a rollback or restore row may stay queued with no
// queued or running job before it is failed.
const staleActionAge = 30 * time.Minute

// SweepStaleActions fails queued rollback_command and restore rows older than 30
// minutes that have no queued or running job (a lost or refused job), with code
// "interrupted", so they stop holding the app's one-action slot. It returns how
// many it closed.
func SweepStaleActions(ctx context.Context, d deps.Deps) int {
	if d.Q == nil {
		return 0
	}
	n, err := d.Q.FailStaleQueuedReleaseActions(ctx, staleActionAge.Seconds())
	if err != nil {
		if ctx.Err() == nil && d.Log != nil {
			d.Log.Warn("stale release action sweep failed")
		}
		return 0
	}
	return int(n)
}

// SweepStats says what one pass did (for tests and the log).
type SweepStats struct {
	TmpRemoved, OrphansRemoved, RowsPruned, StaleFailed, OverKeptPruned int
}

// Sweep is one pass. It deletes only direct children of the snapshots directory
// whose names are exactly <uuid>.dump.age or <uuid>.dump.age.tmp; any other file
// is left alone.
func (m *Manager) Sweep(ctx context.Context) SweepStats {
	var st SweepStats
	if m.d.Q == nil || checkDir(m.cfg.Dir) != nil {
		return st
	}
	if err := m.ensureDir(); err != nil {
		m.log.Warn("snapshot sweep: directory is not usable")
		return st
	}
	mu.Lock()
	defer mu.Unlock()

	// 1. The directory first, then the rows. A file is renamed to its final name
	// only after its row exists, so a file seen here is in the rows read below.
	entries, err := os.ReadDir(m.cfg.Dir)
	if err != nil {
		m.log.Warn("snapshot sweep: directory could not be read")
		return st
	}
	var finals []string
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		if finalNameRe.MatchString(e.Name()) {
			finals = append(finals, e.Name())
		}
	}
	st.TmpRemoved = m.removeTmp(tmpMaxAge)

	// 2. Rows still writing after an hour belong to a dead process.
	if n, err := m.d.Q.FailStaleWritingSnapshots(ctx, tmpMaxAge.Seconds()); err != nil {
		if ctx.Err() == nil {
			m.log.Warn("snapshot sweep failed", "step", "stale")
		}
		return st
	} else {
		st.StaleFailed = int(n)
	}

	// 3. Files with no live row.
	refs, err := m.d.Q.ListSnapshotFileRefs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.log.Warn("snapshot sweep failed", "step", "refs")
		}
		return st
	}
	known := make(map[string]bool, len(refs))
	for _, r := range refs {
		if r.FileName.Valid {
			known[r.FileName.String] = true
		}
	}
	for _, name := range finals {
		if !known[name] {
			m.removeFile(name)
			st.OrphansRemoved++
		}
	}

	// 4. Ready rows whose file is gone. Stat each one now: a ready row's file was
	// renamed before the row became ready, so a missing file is really missing.
	var gone []uuid.UUID
	for _, r := range refs {
		if r.Status != string(contracts.SnapshotReady) || !r.FileName.Valid {
			continue
		}
		p, err := pathIn(m.cfg.Dir, r.FileName.String)
		if err != nil {
			gone = append(gone, r.ID) // a name the writer never makes
			continue
		}
		if _, err := os.Lstat(p); errors.Is(err, os.ErrNotExist) {
			gone = append(gone, r.ID)
		}
	}
	if len(gone) > 0 {
		n, err := m.d.Q.PruneSnapshotsWithoutFile(ctx, gone)
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("snapshot sweep failed", "step", "missing")
			}
		} else {
			st.RowsPruned = int(n)
		}
	}

	// 5. Safety net for the keep-three rule.
	groups, err := m.d.Q.ListSnapshotGroupsOverKept(ctx, int32(m.cfg.Kept))
	if err == nil {
		for _, g := range groups {
			n, _ := m.pruneToLocked(ctx, g.DatabaseID, contracts.SnapshotKind(g.Kind), m.cfg.Kept, uuid.Nil)
			st.OverKeptPruned += n
		}
	}
	if st != (SweepStats{}) {
		m.log.Info("snapshot sweep", "tmp_removed", st.TmpRemoved, "orphans_removed", st.OrphansRemoved,
			"rows_pruned", st.RowsPruned, "stale_failed", st.StaleFailed, "over_kept_pruned", st.OverKeptPruned)
	}
	return st
}

// removeTmp deletes *.tmp files older than age (0 means all). It returns how many.
func (m *Manager) removeTmp(age time.Duration) int {
	entries, err := os.ReadDir(m.cfg.Dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if !e.Type().IsRegular() || !tmpNameRe.MatchString(e.Name()) {
			continue
		}
		if age > 0 {
			info, err := e.Info()
			if err != nil || time.Since(info.ModTime()) < age {
				continue
			}
		}
		p, err := pathIn(m.cfg.Dir, e.Name())
		if err != nil {
			continue
		}
		if os.Remove(p) == nil {
			n++
		}
	}
	return n
}
