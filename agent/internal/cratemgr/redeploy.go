package cratemgr

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RedeployTarget is a linked app with a live deployment to repeat.
type RedeployTarget struct {
	AppID, ProjectID, BuildID uuid.UUID
	ImageRef                  string
	CommitSha, CommitMessage  pgtype.Text
}

// Redeployer queues the redeploy of a link's app (a rotation).
type Redeployer interface {
	// RedeployTargets is the link's app when it has a live deployment and no queued one.
	RedeployTargets(ctx context.Context, linkID uuid.UUID) ([]RedeployTarget, error)
	// QueueRedeploy inserts the deployment and its deploy job in one transaction.
	QueueRedeploy(ctx context.Context, t RedeployTarget, requester uuid.UUID) error
}

// poolRedeployer queues redeploys with the same two inserts the build uses (as dbmgr does).
type poolRedeployer struct{ pool *pgxpool.Pool }

func (r *poolRedeployer) RedeployTargets(ctx context.Context, linkID uuid.UUID) ([]RedeployTarget, error) {
	rows, err := db.New(r.pool).ListCrateRedeployTargets(ctx, linkID)
	if err != nil {
		return nil, err
	}
	out := make([]RedeployTarget, len(rows))
	for i, x := range rows {
		out[i] = RedeployTarget{AppID: x.AppID, ProjectID: x.ProjectID, BuildID: x.BuildID, ImageRef: x.ImageRef, CommitSha: x.CommitSha, CommitMessage: x.CommitMessage}
	}
	return out, nil
}

func (r *poolRedeployer) QueueRedeploy(ctx context.Context, t RedeployTarget, requester uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := db.New(tx)
	by := uuid.NullUUID{UUID: requester, Valid: requester != uuid.Nil}
	depID, err := q.InsertDeployment(ctx, db.InsertDeploymentParams{
		AppID: t.AppID, BuildID: t.BuildID, Trigger: string(contracts.DeployTriggerRedeploy), ImageRef: t.ImageRef,
		CommitSha: t.CommitSha, CommitMessage: t.CommitMessage.String, RequestedBy: by,
	})
	if err != nil {
		return fmt.Errorf("insert deployment: %w", err)
	}
	payload, _ := json.Marshal(contracts.DeployPayload{DeploymentID: depID.String()})
	if _, err := q.InsertJob(ctx, db.InsertJobParams{
		Type: string(contracts.JobDeploy), Payload: payload,
		ProjectID: uuid.NullUUID{UUID: t.ProjectID, Valid: true}, RequestedBy: by,
	}); err != nil {
		return fmt.Errorf("insert deploy job: %w", err)
	}
	return tx.Commit(ctx)
}
