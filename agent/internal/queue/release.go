package queue

import (
	"context"
	"encoding/json"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// isReleaseAction reports whether the job is one of the two rollback
// actions. Each has a queued release_runs row that holds the app's one-action slot
// (a unique index) until a handler claims it; a job that ends without a handler
// having claimed it must free the slot.
func isReleaseAction(jobType string) bool {
	return jobType == string(contracts.JobReleaseRollback) || jobType == string(contracts.JobReleaseRestore)
}

// failReleaseAction closes the still-queued run of a rollback or restore job that
// was refused or ran out of attempts, with a fixed code. A row a handler already
// claimed is not touched (the handler closes it itself).
func (w *Worker) failReleaseAction(ctx context.Context, job db.Job, code string) {
	var p struct {
		RunID string `json:"run_id"`
	}
	if json.Unmarshal(job.Payload, &p) != nil {
		return
	}
	id, err := uuid.Parse(p.RunID)
	if err != nil {
		return
	}
	if !job.ProjectID.Valid {
		return
	}
	if !job.RequestedBy.Valid {
		// The requester was deleted (or never set): the row's requester is NULL
		// too, and nothing else would ever close it. Scoped by run id and project.
		if _, err := w.q.FailQueuedReleaseActionNoRequester(ctx, db.FailQueuedReleaseActionNoRequesterParams{
			ID: id, ProjectID: job.ProjectID.UUID, ErrorCode: pgtype.Text{String: code, Valid: true},
		}); err != nil {
			w.log.Error("fail queued release action failed", "run_id", id, "err", err)
		}
		return
	}
	if _, err := w.q.FailQueuedReleaseAction(ctx, db.FailQueuedReleaseActionParams{
		ID: id, ProjectID: job.ProjectID.UUID, RequestedBy: job.RequestedBy,
		ErrorCode: pgtype.Text{String: code, Valid: true},
	}); err != nil {
		w.log.Error("fail queued release action failed", "run_id", id, "err", err)
	}
}
