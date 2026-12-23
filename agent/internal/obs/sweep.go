package obs

import (
	"context"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/contracts"
)

// SweepEvery is how often the sweeper runs.
const SweepEvery = 30 * time.Second

// Retention of what the sweeper deletes or nulls.
const (
	InputKeep      = 10 * time.Minute                                           // a sealed input is nulled after this
	RequestKeep    = 30 * 24 * time.Hour                                        // request metadata
	CrashLinesKeep = time.Duration(contracts.ObsCrashKeepDays) * 24 * time.Hour // app_runtime_events.last_lines
	CrashFactsKeep = 90 * 24 * time.Hour                                        // app_runtime_events rows
	JobsKeep       = 24 * time.Hour                                             // finished query and tail jobs
	TailStale      = time.Duration(contracts.ObsTailStaleSecs) * time.Second
	TailMaxAge     = time.Duration(contracts.ObsTailMaxMinutes) * time.Minute
)

// JobBatch is how many jobs one DeleteOldObsJobs call deletes at most (the LIMIT in
// db/queries/obs_agent.sql); MaxJobBatches bounds one pass to 20,000 rows.
const (
	JobBatch      = 1000
	MaxJobBatches = 20
)

// SweepStore is the part of *db.Queries the sweeper uses. It names every
// statement the sweeper may run: nothing here touches a table other than
// obs_requests, obs_results, app_runtime_events and, for finished logs_query,
// metrics_query and logs_tail jobs only, jobs.
type SweepStore interface {
	EndRunningObsRequestsAtStart(ctx context.Context, at time.Time) (int64, error)
	EndStaleObsTails(ctx context.Context, arg db.EndStaleObsTailsParams) (int64, error)
	DeleteExpiredObsResults(ctx context.Context, at time.Time) (int64, error)
	NullStaleObsInputs(ctx context.Context, before time.Time) (int64, error)
	DeleteOldObsRequests(ctx context.Context, before time.Time) (int64, error)
	NullOldRuntimeEventLines(ctx context.Context, before time.Time) (int64, error)
	DeleteOldRuntimeEvents(ctx context.Context, before time.Time) (int64, error)
	DeleteOldObsJobs(ctx context.Context, before time.Time) (int64, error)
}

var _ SweepStore = (*db.Queries)(nil)

// SweepCounts is what one pass did (counts only).
type SweepCounts struct {
	Results, Inputs, Requests, Tails, Lines, Events, Jobs int64
}

// SweepOnce runs every rule once at now: stale (30 s unseen) and over-age (30
// minutes) tails ended, expired results deleted, leftover inputs nulled (10
// minutes), crash lines nulled (30 days) and crash rows deleted (90 days),
// request metadata deleted (30 days), finished query and tail jobs deleted (1
// day, in batches of JobBatch). The first error stops the pass.
func SweepOnce(ctx context.Context, st SweepStore, now time.Time) (SweepCounts, error) {
	var c SweepCounts
	var err error
	if c.Tails, err = st.EndStaleObsTails(ctx, db.EndStaleObsTailsParams{At: now, TooOld: now.Add(-TailMaxAge), Stale: now.Add(-TailStale)}); err != nil {
		return c, err
	}
	if c.Results, err = st.DeleteExpiredObsResults(ctx, now); err != nil {
		return c, err
	}
	if c.Inputs, err = st.NullStaleObsInputs(ctx, now.Add(-InputKeep)); err != nil {
		return c, err
	}
	if c.Lines, err = st.NullOldRuntimeEventLines(ctx, now.Add(-CrashLinesKeep)); err != nil {
		return c, err
	}
	if c.Events, err = st.DeleteOldRuntimeEvents(ctx, now.Add(-CrashFactsKeep)); err != nil {
		return c, err
	}
	if c.Requests, err = st.DeleteOldObsRequests(ctx, now.Add(-RequestKeep)); err != nil {
		return c, err
	}
	for i := 0; i < MaxJobBatches; i++ {
		n, err := st.DeleteOldObsJobs(ctx, now.Add(-JobsKeep))
		c.Jobs += n
		if err != nil {
			return c, err
		}
		if n < JobBatch {
			break
		}
	}
	return c, nil
}

// Sweep runs until ctx ends. At start it ends every request still marked
// running (the previous process was doing it; code agent_restart), then it
// sweeps at once and every SweepEvery. It logs counts only.
func Sweep(ctx context.Context, d deps.Deps) {
	if d.Q == nil {
		return
	}
	if _, err := d.Q.EndRunningObsRequestsAtStart(ctx, time.Now()); err != nil && ctx.Err() == nil {
		d.Log.Warn("observability: could not end requests left running")
	}
	t := time.NewTicker(SweepEvery)
	defer t.Stop()
	for {
		if c, err := SweepOnce(ctx, d.Q, time.Now()); err != nil {
			if ctx.Err() != nil {
				return
			}
			d.Log.Warn("observability sweep failed")
		} else if c != (SweepCounts{}) {
			d.Log.Info("observability sweep", "results", c.Results, "inputs", c.Inputs, "tails", c.Tails,
				"crash_lines", c.Lines, "crash_rows", c.Events, "requests", c.Requests, "jobs", c.Jobs)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
