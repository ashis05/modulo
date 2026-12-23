package queue

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// jobHeartbeat keeps a running job's heartbeat fresh. If the database says
// this agent no longer owns the job (the reaper took it), it cancels the job.
func (w *Worker) jobHeartbeat(base context.Context, id int64, cancel context.CancelFunc, stop <-chan struct{}, log *slog.Logger) {
	t := time.NewTicker(w.opt.Heartbeat)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			n, err := w.q.HeartbeatJob(base, db.HeartbeatJobParams{ID: id, LockedBy: w.agentID()})
			if err != nil {
				log.Warn("job heartbeat failed", "err", err)
				continue
			}
			if n == 0 {
				log.Warn("job no longer owned by this agent, cancelling it")
				cancel()
				return
			}
		}
	}
}

// agentHeartbeat upserts this agent's row so the panel can show it is alive.
func (w *Worker) agentHeartbeat(ctx, base context.Context) {
	beat := func() {
		err := w.q.UpsertAgentHeartbeat(base, db.UpsertAgentHeartbeatParams{
			AgentID:       w.opt.AgentID,
			Version:       pgtype.Text{String: w.opt.Version, Valid: true},
			RunningBuilds: w.buildsActive.Load(),
		})
		if err != nil && ctx.Err() == nil {
			w.log.Warn("agent heartbeat failed", "err", err)
		}
	}
	beat()
	t := time.NewTicker(w.opt.Heartbeat)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			beat()
		}
	}
}

// reaper requeues running jobs whose heartbeat stopped.
func (w *Worker) reaper(ctx, base context.Context) {
	t := time.NewTicker(w.opt.Reap)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			w.ReapOnce(base)
		}
	}
}

// ReapOnce runs one reaper pass.
func (w *Worker) ReapOnce(ctx context.Context) {
	rows, err := w.q.ReapStaleJobs(ctx, w.opt.StaleAfter.Seconds())
	if err != nil {
		if ctx.Err() == nil {
			w.log.Error("reaper failed", "err", err)
		}
		return
	}
	for _, r := range rows {
		w.log.Warn("job heartbeat lost", "job_id", r.ID, "job_type", r.Type, "now", r.Status)
		switch r.Status {
		case "queued":
			w.resetBuild(ctx, r.Type, r.Payload)
		case "failed":
			w.failBuild(ctx, db.Job{Type: r.Type, Payload: r.Payload}, "The build was interrupted and ran out of attempts")
		}
	}
	if len(rows) > 0 {
		w.Wake()
	}
}

// listen waits for NOTIFY jobs on a dedicated connection and wakes the loop.
// On any error it reconnects with a back-off; the poll covers the gap.
func (w *Worker) listen(ctx context.Context) {
	wait := time.Second
	for ctx.Err() == nil {
		err := w.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		w.log.Warn("jobs listener lost, reconnecting", "err", err, "in", wait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 30*time.Second)
	}
}

func (w *Worker) listenOnce(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, w.pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, "LISTEN jobs"); err != nil {
		return err
	}
	w.Wake() // catch anything queued before LISTEN began
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		w.Wake()
	}
}
