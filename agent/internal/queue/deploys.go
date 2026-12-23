package queue

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// The queue keeps a deploy job's deployment row in step with the job, the
// same way it does for builds: a retry starts from a clean slate, a job that
// gives up fails the row, and a refused job cancels it.

// deploymentID reads the deployment_id of a deploy job's payload.
func deploymentID(payload []byte) (uuid.UUID, bool) {
	var p struct {
		DeploymentID string `json:"deployment_id"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(p.DeploymentID)
	return id, err == nil
}

func (w *Worker) resetDeployment(ctx context.Context, payload []byte) {
	id, ok := deploymentID(payload)
	if !ok {
		return
	}
	if err := w.q.ResetDeploymentToQueued(ctx, id); err != nil {
		w.log.Error("reset deployment failed", "deployment_id", id, "err", err)
		return
	}
	if err := w.q.DeleteDeploymentLogLines(ctx, id); err != nil {
		w.log.Error("clear deploy log failed", "deployment_id", id, "err", err)
	}
}

func (w *Worker) failDeployment(ctx context.Context, payload []byte, msg string) {
	id, ok := deploymentID(payload)
	if !ok {
		return
	}
	msg = strings.Replace(msg, "The build", "The deployment", 1)
	if err := w.q.MarkDeploymentFailed(ctx, db.MarkDeploymentFailedParams{ID: id, Error: pgtype.Text{String: msg, Valid: true}}); err != nil {
		w.log.Error("fail deployment failed", "deployment_id", id, "err", err)
	}
	_ = w.q.InsertDeploymentLogLine(ctx, db.InsertDeploymentLogLineParams{DeploymentID: id, Line: "Deployment failed: " + msg})
}

func (w *Worker) refuseDeployment(ctx context.Context, payload []byte) {
	id, ok := deploymentID(payload)
	if !ok {
		return
	}
	msg := "Cancelled: the person who requested this deployment no longer has permission to deploy."
	if err := w.q.InsertDeploymentLogLine(ctx, db.InsertDeploymentLogLineParams{DeploymentID: id, Line: msg}); err != nil {
		w.log.Error("write refusal log line failed", "err", err)
	}
	if err := w.q.CancelDeploymentIfActive(ctx, db.CancelDeploymentIfActiveParams{ID: id, Error: pgtype.Text{String: msg, Valid: true}}); err != nil {
		w.log.Error("cancel deployment failed", "err", err)
	}
}
