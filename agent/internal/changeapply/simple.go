package changeapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// applySimple applies a build, redeploy or rollback request: it inserts the
// build or deployment and its job exactly as the panel does, with the approver
// as requester and change_request_id set, and marks the request applied, all in
// one transaction.
func (s *Service) applySimple(ctx context.Context, job db.Job, p contracts.ChangeApplyPayload, loaded db.ChangeRequest) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.q.WithTx(tx)

	// Project lock first, then the request row, so applies in a project run in order.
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
		fail, err = s.applySimpleRows(ctx, q, req)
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

// applySimpleRows does the writes for one build, redeploy or rollback request.
// A non-empty reason means the request cannot run and nothing was written.
func (s *Service) applySimpleRows(ctx context.Context, q *db.Queries, req db.ChangeRequest) (string, error) {
	if !req.AppID.Valid {
		return reasonBadRequest, nil
	}
	kind := contracts.ChangeRequestKind(req.Kind)
	// The stored hash must still describe this request's own columns.
	want := RequestHash(req.Kind, req.ProjectID.String(), req.AppID.UUID.String(), req.CommitSha.String, nullUUIDString(req.SourceDeploymentID))
	if want != req.PlanHash {
		return reasonRequestChanged, nil
	}
	app, err := q.LockAppForChange(ctx, req.AppID.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return reasonAppDeleting, nil
	}
	if err != nil {
		return "", fmt.Errorf("lock app: %w", err)
	}
	if app.ProjectID != req.ProjectID {
		return reasonBadRequest, nil
	}
	if app.Status != string(contracts.AppActive) {
		return reasonAppDeleting, nil
	}
	approver := req.DecidedBy
	by := uuid.NullUUID{UUID: req.ProjectID, Valid: true}
	reqRef := uuid.NullUUID{UUID: req.ID, Valid: true}

	var buildID, depID uuid.UUID
	if kind == contracts.ChangeBuild {
		// A build asked for earlier must not go live over a deployment that
		// went live after the request was made.
		newer, err := q.NewerLiveDeploymentExists(ctx, db.NewerLiveDeploymentExistsParams{AppID: app.ID, Since: req.CreatedAt})
		if err != nil {
			return "", fmt.Errorf("check newer deployment: %w", err)
		}
		if newer {
			return reasonBuildStale, nil
		}
		buildID, err = q.InsertBuildForChange(ctx, db.InsertBuildForChangeParams{
			AppID: app.ID, CommitSha: req.CommitSha, CommitMessage: req.CommitMessage.String,
			Trigger: "manual", RequestedBy: approver, ChangeRequestID: reqRef,
		})
		if err != nil {
			return "", fmt.Errorf("insert build: %w", err)
		}
		payload, _ := json.Marshal(contracts.BuildPayload{BuildID: buildID.String()})
		if _, err := q.InsertJob(ctx, db.InsertJobParams{Type: string(contracts.JobBuild), Payload: payload, ProjectID: by, RequestedBy: approver}); err != nil {
			return "", fmt.Errorf("insert build job: %w", err)
		}
	} else {
		if !req.SourceDeploymentID.Valid {
			return reasonSourceGone, nil
		}
		dep, err := q.GetDeploymentForChange(ctx, db.GetDeploymentForChangeParams{ID: req.SourceDeploymentID.UUID, AppID: app.ID})
		if errors.Is(err, pgx.ErrNoRows) {
			return reasonSourceGone, nil
		}
		if err != nil {
			return "", fmt.Errorf("load deployment: %w", err)
		}
		if dep.ImagePrunedAt != nil || dep.ImageRef == "" {
			return reasonImageGone, nil
		}
		trigger := contracts.DeployTriggerRollback
		if kind == contracts.ChangeRedeploy {
			// "The live image again": only if that deployment is still the live one.
			if !app.CurrentDeploymentID.Valid || app.CurrentDeploymentID.UUID != dep.ID || dep.Status != "live" {
				return reasonNewerDeployment, nil
			}
			trigger = contracts.DeployTriggerRedeploy
		} else if dep.LiveAt == nil {
			return reasonNeverLive, nil
		}
		depID, err = q.InsertDeploymentForChange(ctx, db.InsertDeploymentForChangeParams{
			AppID: app.ID, BuildID: dep.BuildID, Trigger: string(trigger), ImageRef: dep.ImageRef,
			CommitSha: dep.CommitSha, CommitMessage: dep.CommitMessage.String, RequestedBy: approver, ChangeRequestID: reqRef,
		})
		if err != nil {
			return "", fmt.Errorf("insert deployment: %w", err)
		}
		payload, _ := json.Marshal(contracts.DeployPayload{DeploymentID: depID.String()})
		if _, err := q.InsertJob(ctx, db.InsertJobParams{Type: string(contracts.JobDeploy), Payload: payload, ProjectID: by, RequestedBy: approver}); err != nil {
			return "", fmt.Errorf("insert deploy job: %w", err)
		}
	}
	n, err := q.FinishChangeRequest(ctx, req.ID)
	if err != nil {
		return "", fmt.Errorf("mark applied: %w", err)
	}
	if n != 1 {
		return "", errors.New("change request left applying while it was locked")
	}
	extra := map[string]any{"app": app.Slug}
	if buildID != uuid.Nil {
		extra["build_id"] = buildID.String()
	}
	if depID != uuid.Nil {
		extra["deployment_id"] = depID.String()
	}
	if req.SourceDeploymentID.Valid {
		extra["source_deployment_id"] = req.SourceDeploymentID.UUID.String()
	}
	if err := s.audit(ctx, q, req, "change.apply", extra); err != nil {
		return "", err
	}
	return "", nil
}

func nullUUIDString(u uuid.NullUUID) string {
	if !u.Valid {
		return ""
	}
	return u.UUID.String()
}
