package queue

import (
	"context"
	"encoding/json"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/google/uuid"
)

// A change_apply job that the queue gives up on (refused, a permanent error, out
// of attempts, or a lost heartbeat with no attempts left) must not leave its
// request "applying" for ever: the panel shows it as in progress and would never
// let anyone decide it again. The handler fails the request itself for every
// outcome it understands; this is the net under it. The query fails the request
// only while no other change_apply job for it is queued or running, so a stray
// job that is not the approver's cannot kill the real one.

const changeGiveUp = "The change could not be applied. Try again from the panel."

func changeRequestID(payload []byte) (uuid.UUID, bool) {
	var p struct {
		RequestID string `json:"request_id"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(p.RequestID)
	return id, err == nil
}

func (w *Worker) failChangeRequest(ctx context.Context, job db.Job) {
	id, ok := changeRequestID(job.Payload)
	if !ok {
		return
	}
	n, err := w.q.FailChangeRequestForJob(ctx, db.FailChangeRequestForJobParams{ID: id, JobID: job.ID, Error: changeGiveUp})
	if err != nil {
		w.log.Error("fail change request failed", "request_id", id, "err", err)
		return
	}
	if n > 0 {
		w.log.Warn("change request failed with its job", "request_id", id, "job_id", job.ID)
	}
}
