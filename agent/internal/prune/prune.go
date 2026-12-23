// Package prune schedules and runs the daily cleanup: BuildKit cache
// pruning, plus deleting old build log lines and webhook deliveries.
package prune

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/retention"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
	"github.com/moby/buildkit/client"
)

const (
	// Retention is how long log lines and deliveries are kept.
	Retention = 30 * 24 * time.Hour
	// MinInterval is the gap between prune runs.
	MinInterval = 24 * time.Hour
	// ScheduleEvery is how often the agent checks whether a run is due.
	ScheduleEvery = time.Hour
)

// CachePruner frees BuildKit cache down to a size budget.
type CachePruner interface {
	// Prune removes unused cache until at most keepBytes remains and returns
	// the bytes freed.
	Prune(ctx context.Context, keepBytes int64) (freed int64, err error)
}

// BuildKit prunes through the BuildKit client.
type BuildKit struct{ Addr string }

// Prune implements CachePruner. It prunes only unused, non-pinned records
// (All is false), so a cache a running build needs is untouched.
func (b BuildKit) Prune(ctx context.Context, keepBytes int64) (int64, error) {
	c, err := client.New(ctx, b.Addr)
	if err != nil {
		return 0, fmt.Errorf("connect to buildkit: %w", err)
	}
	defer func() { _ = c.Close() }()

	ch := make(chan client.UsageInfo)
	done := make(chan int64)
	go func() {
		var total int64
		for u := range ch {
			total += u.Size
		}
		done <- total
	}()
	err = c.Prune(ctx, ch, client.WithKeepOpt(0, keepBytes, 0, 0))
	close(ch)
	freed := <-done
	if err != nil {
		return freed, fmt.Errorf("buildkit prune: %w", err)
	}
	return freed, nil
}

// Handler returns the handler for the "prune_build_cache" job type.
func Handler(d deps.Deps, p CachePruner) queue.Handler {
	keep := int64(d.Config.BuildCacheKeepGB * (1 << 30))
	return func(ctx context.Context, job db.Job) error {
		freed, err := p.Prune(ctx, keep)
		if err != nil {
			return err
		}
		d.Log.Info("build cache pruned", "freed_mb", freed>>20, "keep_gb", d.Config.BuildCacheKeepGB)
		// The agent's /tmp volume (railpack and mise downloads): old files only.
		if tmpFreed, err := PruneTmp(TmpRoot, time.Now().Add(-TmpMaxAge), d.Log); err != nil {
			d.Log.Warn("agent tmp prune failed", "err", err) // housekeeping; never fails the job
		} else {
			d.Log.Info("agent tmp pruned", "freed_bytes", tmpFreed, "older_than", TmpMaxAge.String())
		}
		return Cleanup(ctx, d.Q, d.Log, time.Now().Add(-Retention))
	}
}

// Cleanup deletes build log lines and webhook deliveries older than cutoff,
// in batches so no lock is held for long. The builds rows stay.
func Cleanup(ctx context.Context, q *db.Queries, log *slog.Logger, cutoff time.Time) error {
	logs, err := batches(ctx, func() (int64, error) { return q.DeleteOldLogLines(ctx, cutoff) })
	if err != nil {
		return fmt.Errorf("delete old log lines: %w", err)
	}
	deliveries, err := batches(ctx, func() (int64, error) { return q.DeleteOldDeliveries(ctx, cutoff) })
	if err != nil {
		return fmt.Errorf("delete old deliveries: %w", err)
	}
	// Finished release runs past the retention, never the newest 50
	// of an app, and the log lines of rollback and restore runs. A release's own
	// output lives in the deployment's log.
	runs, err := batches(ctx, func() (int64, error) {
		return q.DeleteOldReleaseRuns(ctx, db.DeleteOldReleaseRunsParams{Keep: contracts.ReleaseRunsKept, Cutoff: cutoff})
	})
	if err != nil {
		return fmt.Errorf("delete old release runs: %w", err)
	}
	if _, err := batches(ctx, func() (int64, error) { return q.DeleteOldReleaseLogLines(ctx, cutoff) }); err != nil {
		return fmt.Errorf("delete old release log lines: %w", err)
	}
	log.Info("old data deleted", "log_lines", logs, "deliveries", deliveries, "release_runs", runs)
	return nil
}

func batches(ctx context.Context, del func() (int64, error)) (int64, error) {
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		n, err := del()
		if err != nil {
			return total, err
		}
		total += n
		if n < 5000 {
			return total, nil
		}
	}
}

// ScheduleOnce queues a prune job if none is waiting or running and none
// succeeded within MinInterval. It reports whether it inserted one.
func ScheduleOnce(ctx context.Context, q *db.Queries) (bool, error) {
	_, err := q.InsertPeriodicJobIfDue(ctx, db.InsertPeriodicJobIfDueParams{
		Type: string(contracts.JobPruneBuildCache), Payload: []byte(`{}`), MinIntervalSecs: MinInterval.Seconds(),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("schedule prune: %w", err)
	}
	return true, nil
}

// Schedule checks hourly (and once at start) whether a prune is due.
func Schedule(ctx context.Context, q *db.Queries, log *slog.Logger) {
	check := func() {
		inserted, err := ScheduleOnce(ctx, q)
		switch {
		case err != nil && ctx.Err() == nil:
			log.Error("schedule prune failed", "err", err)
		case inserted:
			log.Info("daily prune queued")
		}
		// The weekly registry GC rides on the same hourly check.
		queued, rerr := retention.ScheduleOnce(ctx, q, time.Now())
		switch {
		case rerr != nil && ctx.Err() == nil:
			log.Error("schedule registry prune failed", "err", rerr)
		case queued:
			log.Info("weekly registry prune queued")
		}
	}
	check()
	t := time.NewTicker(ScheduleEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			check()
		}
	}
}
