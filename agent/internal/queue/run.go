package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type panicError struct{ v any }

func (p *panicError) Error() string { return fmt.Sprintf("panic: %v", p.v) }

func stack() string { return string(debug.Stack()) }

// authorize re-checks that the requester still passes the sign-in gate and
// still has the role. Jobs with a
// null requested_by never get here: the verified webhook was the trigger.
func (w *Worker) authorize(ctx context.Context, job db.Job) (bool, error) {
	if authz.PlatformAdminJob(job.Type) {
		return w.authorizePlatformAdmin(ctx, job)
	}
	action, known := authz.JobAction(job.Type)
	if !known {
		return false, nil
	}
	// Ending a desktop login or window only takes access away, so a requester
	// who was blocked since still gets it done (the reaper does the same for
	// their own logins). Their role is checked below as usual.
	if job.Type != "db_access_close" && job.Type != "db_access_remove" {
		access, err := authz.CheckSignIn(ctx, w.q, job.RequestedBy.UUID)
		if err != nil {
			return false, err
		}
		if access != authz.AccessAllowed {
			return false, nil // blocked, or no longer on the allowlist
		}
	}
	isAdmin, err := w.q.IsPlatformAdmin(ctx, job.RequestedBy.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil // the user is gone
	}
	if err != nil {
		return false, fmt.Errorf("check platform admin: %w", err)
	}
	role := ""
	if job.ProjectID.Valid {
		row, err := w.q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: job.ProjectID.UUID, UserID: job.RequestedBy.UUID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return false, fmt.Errorf("check membership: %w", err)
		default:
			role = row.Role
		}
	}
	return authz.Allowed(role, isAdmin, action), nil
}

// authorizePlatformAdmin is the check for platform jobs a person asked for (the
// panel's "Prune now"): the requester must pass the sign-in gate and be a
// platform admin at this moment. No project role counts.
func (w *Worker) authorizePlatformAdmin(ctx context.Context, job db.Job) (bool, error) {
	access, err := authz.CheckSignIn(ctx, w.q, job.RequestedBy.UUID)
	if err != nil {
		return false, err
	}
	if access != authz.AccessAllowed {
		return false, nil
	}
	isAdmin, err := w.q.IsPlatformAdmin(ctx, job.RequestedBy.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check platform admin: %w", err)
	}
	return isAdmin, nil
}

// buildID reads the build_id of a build job's payload.
func buildID(payload []byte) (uuid.UUID, bool) {
	var p struct {
		BuildID string `json:"build_id"`
	}
	if json.Unmarshal(payload, &p) != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(p.BuildID)
	return id, err == nil
}

// resetBuild puts a build row back to queued and clears its log, so a retry
// starts from line 0.
func (w *Worker) resetBuild(ctx context.Context, jobType string, payload []byte) {
	if jobType == "deploy" {
		w.resetDeployment(ctx, payload)
		return
	}
	if jobType != "build" {
		return
	}
	id, ok := buildID(payload)
	if !ok {
		return
	}
	if err := w.q.ResetBuildToQueued(ctx, id); err != nil {
		w.log.Error("reset build failed", "build_id", id, "err", err)
		return
	}
	if err := w.q.DeleteBuildLogLines(ctx, id); err != nil {
		w.log.Error("clear build log failed", "build_id", id, "err", err)
	}
}

func (w *Worker) failBuild(ctx context.Context, job db.Job, msg string) {
	if isReleaseAction(job.Type) {
		w.failReleaseAction(ctx, job, contracts.ReleaseErrInternal)
		return
	}
	if job.Type == "change_apply" {
		w.failChangeRequest(ctx, job)
		return
	}
	if job.Type == "deploy" {
		w.failDeployment(ctx, job.Payload, msg)
		return
	}
	if job.Type != "build" {
		return
	}
	if id, ok := buildID(job.Payload); ok {
		if err := w.q.FailBuildIfActive(ctx, db.FailBuildIfActiveParams{ID: id, Error: pgtype.Text{String: msg, Valid: true}}); err != nil {
			w.log.Error("fail build failed", "build_id", id, "err", err)
		}
	}
}

func safeError(err error) string {
	s := logsink.RedactTokens(err.Error())
	if len(s) > 500 {
		s = s[:500]
	}
	return s
}

// finish records the outcome of a job.
func (w *Worker) finish(base, jctx context.Context, job db.Job, runErr error, log *slog.Logger) {
	// base is cancelled when the shutdown grace expires; the result must still
	// be written, or a finished job stays "running" until its heartbeat goes stale.
	base, cancel := context.WithTimeout(context.WithoutCancel(base), 10*time.Second)
	defer cancel()
	var err error
	id := job.ID
	switch {
	case runErr == nil:
		err = w.q.CompleteJob(base, db.CompleteJobParams{ID: id, AgentID: w.agentID()})
	case errors.Is(runErr, errForbidden):
		w.refuse(base, job)
	case w.shuttingDown.Load() && jctx.Err() != nil:
		// Shutdown: back in the queue without spending the attempt.
		w.resetBuild(base, job.Type, job.Payload)
		err = w.q.RequeueJobUncounted(base, db.RequeueJobUncountedParams{ID: id, AgentID: w.agentID()})
	case IsPermanent(runErr):
		log.Error("job failed", "err", runErr)
		w.failBuild(base, job, "The build could not run: "+safeError(runErr))
		err = w.q.FailJob(base, db.FailJobParams{ID: id, AgentID: w.agentID(), Error: safeError(runErr)})
	case job.Attempts < job.MaxAttempts:
		delay := w.opt.Backoff.Delay(int(job.Attempts), w.opt.Rand())
		log.Warn("job failed, will retry", "err", runErr, "retry_in", delay.Round(time.Second))
		w.resetBuild(base, job.Type, job.Payload)
		err = w.q.RetryJob(base, db.RetryJobParams{ID: id, AgentID: w.agentID(), Error: safeError(runErr), DelaySecs: delay.Seconds()})
	default:
		log.Error("job failed, out of attempts", "err", runErr)
		w.failBuild(base, job, "The build could not run after several attempts")
		err = w.q.FailJob(base, db.FailJobParams{ID: id, AgentID: w.agentID(), Error: safeError(runErr)})
	}
	if err != nil {
		log.Error("record job result failed", "err", err)
	}
}

// refuse handles a job whose requester no longer has the right role.
func (w *Worker) refuse(ctx context.Context, job db.Job) {
	w.log.Warn("job refused: requester lacks the role", "job_id", job.ID, "job_type", job.Type)
	meta, _ := json.Marshal(map[string]any{"job_id": job.ID, "job_type": job.Type})
	if err := w.q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: job.ProjectID, Action: "job.refused",
		Target: pgtype.Text{String: fmt.Sprintf("job:%d", job.ID), Valid: true}, Metadata: meta,
	}); err != nil {
		w.log.Error("audit job.refused failed", "err", err)
	}
	if job.Type == "build" {
		if id, ok := buildID(job.Payload); ok {
			msg := "Cancelled: the person who requested this build no longer has permission to deploy."
			if err := w.q.InsertBuildLogLine(ctx, db.InsertBuildLogLineParams{BuildID: id, Line: msg}); err != nil {
				w.log.Error("write refusal log line failed", "err", err)
			}
			if err := w.q.CancelBuildIfActive(ctx, db.CancelBuildIfActiveParams{ID: id, Error: pgtype.Text{String: msg, Valid: true}}); err != nil {
				w.log.Error("cancel build failed", "err", err)
			}
		}
	}
	if job.Type == "deploy" {
		w.refuseDeployment(ctx, job.Payload)
	}
	if job.Type == "change_apply" {
		w.failChangeRequest(ctx, job)
	}
	if isReleaseAction(job.Type) {
		w.failReleaseAction(ctx, job, contracts.ReleaseErrNotAllowed)
	}
	if err := w.q.FailJob(ctx, db.FailJobParams{ID: job.ID, AgentID: w.agentID(), Error: "forbidden"}); err != nil {
		w.log.Error("fail refused job failed", "err", err)
	}
}
