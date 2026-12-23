package dbdump

import (
	"context"
	"time"

	"github.com/ashis05/modulo/agent/internal/deps"
)

// Recover runs once at agent start, before the worker takes jobs: nothing is
// running yet, so every dump marked running belongs to a dead process. They are
// failed and their chunks deleted.
func Recover(ctx context.Context, d deps.Deps) {
	if d.Q == nil {
		return
	}
	if _, err := d.Q.FailRunningDbDumps(ctx); err != nil && ctx.Err() == nil {
		d.Log.Warn("db dump recovery failed")
	}
	if _, err := d.Q.SweepDbDumpChunks(ctx); err != nil && ctx.Err() == nil {
		d.Log.Warn("db dump chunk recovery failed")
	}
}

// StartSweeper runs until ctx ends. At start and every minute it ends dumps past
// their expiry (a download that never finished included), fails dumps stuck
// running for 30 minutes, deletes the chunks of every finished dump, and removes
// metadata older than 30 days. When the chunk table is empty it asks for a VACUUM
// if dead tuples are waiting, so the disk comes back at once, not at autovacuum's
// pace. The panel loses its keys on a restart, so a ready dump nobody can open is
// simply left to expire.
func StartSweeper(ctx context.Context, d deps.Deps) {
	if d.Pool == nil || d.Q == nil {
		return
	}
	Sweep(ctx, d)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			Sweep(ctx, d)
		}
	}
}

// Sweep is one pass.
func Sweep(ctx context.Context, d deps.Deps) {
	warn := func(step string, err error) bool {
		if err != nil && ctx.Err() == nil {
			d.Log.Warn("db dump sweep failed", "step", step)
		}
		return err == nil
	}
	_, err := d.Q.SweepDbDumpsExpire(ctx)
	warn("expire", err)
	_, err = d.Q.SweepDbDumpsStale(ctx)
	warn("stale", err)
	_, err = d.Q.SweepDbDumpsQueued(ctx)
	warn("queued", err)
	_, err = d.Q.SweepDbDumpChunks(ctx)
	warn("chunks", err)
	_, err = d.Q.SweepDbDumpRows(ctx)
	warn("rows", err)
	vacuumIfEmpty(ctx, d)
}

// vacuumIfEmpty frees the dead space of the chunk table once nothing live is in it.
func vacuumIfEmpty(ctx context.Context, d deps.Deps) {
	var live, dead int64
	err := d.Pool.QueryRow(ctx, `SELECT COALESCE(n_live_tup, 0), COALESCE(n_dead_tup, 0)
		FROM pg_stat_user_tables WHERE relname = 'db_dump_chunks'`).Scan(&live, &dead)
	if err != nil || live > 0 || dead == 0 {
		return
	}
	if _, err := d.Pool.Exec(ctx, `VACUUM db_dump_chunks`); err != nil && ctx.Err() == nil {
		d.Log.Warn("db dump chunk vacuum failed (autovacuum will reclaim the space)")
	}
}
