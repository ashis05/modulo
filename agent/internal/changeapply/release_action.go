package changeapply

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// A member's "Undo last migration" or "Restore database" is a change
// request (kind release_rollback or release_restore). An admin's approval turns it
// into the queued release_runs row and the release_rollback or release_restore job,
// both in the approver's name, and the request is marked applied. The job's handler
// (agent/internal/releasectl) checks everything again, so a request that was
// right when filed cannot do more than the approver could do now.

const (
	reasonNoRollbackCommand = "The app has no rollback command now, so nothing was applied."
	reasonNotLive           = "The app has no live deployment, so nothing was applied."
	reasonSnapshotGone      = "The snapshot this request was for no longer exists, so nothing was applied."
	reasonReleaseBusy       = "An undo or restore is already running for this app, so nothing was applied. Ask again when it has finished."
)

// ReleaseRequestHash is the plan hash of a release_rollback or release_restore
// request: lowercase hex SHA-256 of kind, projectID, appID and the snapshot id
// ("" for a rollback), joined by "\n". The panel computes the same value
// (releasePlanHash in panel/src/server/routes/releases.ts).
func ReleaseRequestHash(kind, projectID, appID, snapshotID string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{kind, projectID, appID, snapshotID}, "\n")))
	return hex.EncodeToString(sum[:])
}

// applyReleaseAction applies a release_rollback or release_restore request.
func (s *Service) applyReleaseAction(ctx context.Context, job db.Job, p contracts.ChangeApplyPayload, loaded db.ChangeRequest) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)

	if err := lockProject(ctx, tx, loaded.ProjectID); err != nil {
		return err
	}
	req, skip, fail, err := s.preflight(ctx, q, job, p, loaded.ID)
	if err != nil {
		return err
	}
	if skip {
		return nil
	}
	if fail == "" {
		fail, err = s.applyReleaseActionRows(ctx, q, req)
		if err != nil {
			return err
		}
	}
	if fail != "" {
		if err := s.failRequest(ctx, q, req, fail); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func (s *Service) applyReleaseActionRows(ctx context.Context, q *db.Queries, req db.ChangeRequest) (string, error) {
	if !req.AppID.Valid {
		return reasonBadRequest, nil
	}
	kind := contracts.ChangeRequestKind(req.Kind)
	snapID := ""
	if req.ReleaseSnapshotID.Valid {
		snapID = req.ReleaseSnapshotID.UUID.String()
	}
	if req.PlanHash != ReleaseRequestHash(req.Kind, req.ProjectID.String(), req.AppID.UUID.String(), snapID) {
		return reasonRequestChanged, nil
	}
	if _, err := q.LockAppForChange(ctx, req.AppID.UUID); errors.Is(err, pgx.ErrNoRows) {
		return reasonAppDeleting, nil
	} else if err != nil {
		return "", fmt.Errorf("lock app: %w", err)
	}
	app, err := q.GetAppRelease(ctx, req.AppID.UUID)
	if err != nil {
		return "", fmt.Errorf("load app: %w", err)
	}
	if app.ProjectID != req.ProjectID {
		return reasonBadRequest, nil
	}
	if app.Status != string(contracts.AppActive) {
		return reasonAppDeleting, nil
	}
	busy, err := q.ReleaseActionActiveForApp(ctx, app.ID)
	if err != nil {
		return "", fmt.Errorf("check running action: %w", err)
	}
	if busy {
		return reasonReleaseBusy, nil
	}
	approver := req.DecidedBy
	run := db.InsertReleaseActionRunParams{
		AppID: app.ID, ProjectID: app.ProjectID, Kind: string(contracts.ReleaseKindRollback),
		RequestedBy: approver, ChangeRequestID: uuid.NullUUID{UUID: req.ID, Valid: true},
	}
	jobType := contracts.JobReleaseRollback
	extra := map[string]any{"app": app.Slug}
	if kind == contracts.ChangeReleaseRollback {
		if !app.RollbackCommand.Valid || app.RollbackCommand.String == "" {
			return reasonNoRollbackCommand, nil
		}
		if !app.CurrentDeploymentID.Valid {
			return reasonNotLive, nil
		}
		run.Command = pgtype.Text{String: app.RollbackCommand.String, Valid: true}
	} else {
		jobType = contracts.JobReleaseRestore
		run.Kind = string(contracts.ReleaseKindRestore)
		if !req.ReleaseSnapshotID.Valid {
			return reasonSnapshotGone, nil
		}
		snap, err := q.GetSnapshot(ctx, req.ReleaseSnapshotID.UUID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && snap.Status != string(contracts.SnapshotReady)) {
			return reasonSnapshotGone, nil
		}
		if err != nil {
			return "", fmt.Errorf("load snapshot: %w", err)
		}
		linked, err := q.MigrationsAppLinked(ctx, db.MigrationsAppLinkedParams{AppID: app.ID, DatabaseID: snap.DatabaseID, ProjectID: app.ProjectID})
		if err != nil {
			return "", fmt.Errorf("check link: %w", err)
		}
		if snap.AppID != app.ID || snap.ProjectID != app.ProjectID || !linked {
			return reasonBadRequest, nil
		}
		run.SnapshotID = uuid.NullUUID{UUID: snap.ID, Valid: true}
		extra["snapshot_id"] = snap.ID.String()
	}
	runID, err := q.InsertReleaseActionRun(ctx, run)
	if err != nil {
		return "", fmt.Errorf("insert release run: %w", err)
	}
	payload, _ := json.Marshal(map[string]string{"run_id": runID.String()})
	if _, err := q.InsertJob(ctx, db.InsertJobParams{
		Type: string(jobType), Payload: payload,
		ProjectID: uuid.NullUUID{UUID: req.ProjectID, Valid: true}, RequestedBy: approver,
	}); err != nil {
		return "", fmt.Errorf("insert release job: %w", err)
	}
	n, err := q.FinishChangeRequest(ctx, req.ID)
	if err != nil {
		return "", fmt.Errorf("mark applied: %w", err)
	}
	if n != 1 {
		return "", errors.New("change request left applying while it was locked")
	}
	extra["run_id"] = runID.String()
	if err := s.audit(ctx, q, req, "change.apply", extra); err != nil {
		return "", err
	}
	return "", nil
}
