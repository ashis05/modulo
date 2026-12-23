package changeapply

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Fixed failure texts. They are shown to people in the panel, so they hold no
// row data, no names from files and nothing secret.
const (
	reasonApproverGone    = "The person who approved this no longer has permission to approve changes in this project."
	reasonRequestChanged  = "This request changed after it was approved, so nothing was applied. Open it again."
	reasonAppDeleting     = "The app is being deleted, so nothing was applied."
	reasonSourceGone      = "The deployment this request was for no longer exists, so nothing was applied."
	reasonImageGone       = "The image for that deployment has been cleaned up, so it cannot be run again. Build the app again instead."
	reasonNeverLive       = "That deployment never went live, so it cannot be promoted."
	reasonNewerDeployment = "A newer deployment went live after this was requested, so redeploying the older one would undo it. Nothing was applied."
	reasonBuildStale      = "A newer deployment went live after this was requested. Ask again if it is still needed."
	reasonBranchMoved     = "The branch has moved past this commit, so its files can no longer be read. Nothing was applied. Push again or ask again."
	reasonGiveUp          = "The change could not be applied. Try again from the panel."
	reasonBadRequest      = "This request is not in a state that can be applied."
)

// Service runs change_apply jobs.
type Service struct {
	pool *pgxpool.Pool
	q    *db.Queries
	log  *slog.Logger
	d    deps.Deps
	// Hooks for tests: called between the stages of a push apply, so a test can
	// stop the job at exactly that point (a crash) and run it again.
	afterStage func(stage string) error
	// Files reads modulo.yml of a connected repo at a commit (push requests).
	Files FileReader
}

// New builds the handler for the change_apply job type.
func New(d deps.Deps) *Service {
	return &Service{pool: d.Pool, q: d.Q, log: d.Log, d: d}
}

// Handle is the change_apply job handler.
func (s *Service) Handle(ctx context.Context, job db.Job) error {
	var p contracts.ChangeApplyPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(fmt.Errorf("bad change_apply payload: %w", err))
	}
	id, err := uuid.Parse(p.RequestID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("bad request id in payload: %w", err))
	}
	if !job.RequestedBy.Valid {
		return queue.Permanent(errors.New("change_apply has no requester"))
	}
	req, err := s.q.GetChangeRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.Warn("change_apply for a request that no longer exists", "request_id", id)
		return nil // the app or project was deleted meanwhile
	}
	if err != nil {
		return fmt.Errorf("load change request: %w", err)
	}
	if req.Status != string(contracts.ChangeApplying) {
		// A second job, or a retry after the commit: nothing to do, and no clone.
		s.log.Info("change request is not applying, nothing to do", "request_id", id, "status", req.Status)
		return nil
	}
	switch contracts.ChangeRequestKind(req.Kind) {
	case contracts.ChangeBuild, contracts.ChangeRedeploy, contracts.ChangeRollback:
		return s.applySimple(ctx, job, p, req)
	case contracts.ChangeReleaseRollback, contracts.ChangeReleaseRestore:
		return s.applyReleaseAction(ctx, job, p, req) // the approver's undo or restore
	case contracts.ChangePush:
		return s.applyPush(ctx, job, p, req)
	}
	return queue.Permanent(fmt.Errorf("unknown change request kind %q", req.Kind))
}

// lockProject takes the per-project apply lock for the rest of the transaction.
// It is a different key from dbmgr's modulo.yml lock on purpose: a push apply
// creates databases through dbmgr while holding this one.
func lockProject(ctx context.Context, tx pgx.Tx, projectID uuid.UUID) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "modulo:change-apply:"+projectID.String()); err != nil {
		return fmt.Errorf("lock project: %w", err)
	}
	return nil
}

// preflight is what every apply checks first, inside the transaction and under
// the project lock, on the locked request row. It returns:
//   - skip: the request is not applying any more (a second job, or a retry
//     after the commit). Nothing to do.
//   - fail: a plain reason; the caller fails the request with it.
//   - err: a Permanent error for a job that must not run (wrong project or
//     requester; the request is left to its real job) or an infrastructure fault.
func (s *Service) preflight(ctx context.Context, q *db.Queries, job db.Job, p contracts.ChangeApplyPayload, id uuid.UUID) (req db.ChangeRequest, skip bool, fail string, err error) {
	req, err = q.LockChangeRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return req, true, "", nil
	}
	if err != nil {
		return req, false, "", fmt.Errorf("lock change request: %w", err)
	}
	if req.Status != string(contracts.ChangeApplying) {
		s.log.Info("change request is not applying, nothing to do", "request_id", id, "status", req.Status)
		return req, true, "", nil
	}
	if !job.ProjectID.Valid || job.ProjectID.UUID != req.ProjectID {
		return req, false, "", queue.Permanent(errors.New("change_apply job and request are in different projects"))
	}
	if !req.DecidedBy.Valid || req.DecidedBy.UUID != job.RequestedBy.UUID {
		return req, false, "", queue.Permanent(errors.New("change_apply requester is not the person who decided the request"))
	}
	ok, err := approverAllowed(ctx, q, req.ProjectID, req.DecidedBy.UUID)
	if err != nil {
		return req, false, "", err
	}
	if !ok {
		return req, false, reasonApproverGone, nil
	}
	if p.PlanHash != req.PlanHash {
		return req, false, reasonRequestChanged, nil
	}
	return req, false, "", nil
}

// approverAllowed re-checks, right now, that the person still passes the
// sign-in gate and has deploy.approve in the project.
func approverAllowed(ctx context.Context, q *db.Queries, projectID, userID uuid.UUID) (bool, error) {
	access, err := authz.CheckSignIn(ctx, q, userID)
	if err != nil {
		return false, err
	}
	if access != authz.AccessAllowed {
		return false, nil
	}
	isAdmin, err := q.IsPlatformAdmin(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check platform admin: %w", err)
	}
	role := ""
	m, err := q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: projectID, UserID: userID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return false, fmt.Errorf("check membership: %w", err)
	default:
		role = m.Role
	}
	return authz.Allowed(role, isAdmin, "deploy.approve"), nil
}

// failRequest moves the locked request from applying to failed and audits it.
func (s *Service) failRequest(ctx context.Context, q *db.Queries, req db.ChangeRequest, reason string) error {
	n, err := q.FailChangeRequest(ctx, db.FailChangeRequestParams{ID: req.ID, Error: reason})
	if err != nil {
		return fmt.Errorf("fail change request: %w", err)
	}
	if n == 0 {
		return nil
	}
	s.log.Warn("change request failed", "request_id", req.ID, "kind", req.Kind, "reason", reason)
	return s.audit(ctx, q, req, "change.failed", map[string]any{"reason": reason})
}

// audit writes one entry for the request, attributed to the person who decided.
func (s *Service) audit(ctx context.Context, q *db.Queries, req db.ChangeRequest, action string, extra map[string]any) error {
	meta := map[string]any{"request_id": req.ID.String(), "kind": req.Kind}
	if req.CommitSha.Valid {
		meta["commit_sha"] = req.CommitSha.String
	}
	if req.RequestedBy.Valid {
		meta["requested_by"] = req.RequestedBy.UUID.String()
	}
	if req.PusherLogin.Valid {
		meta["pusher_login"] = req.PusherLogin.String
	}
	if req.PusherGithubID.Valid {
		meta["pusher_github_id"] = req.PusherGithubID.Int64
	}
	for k, v := range extra {
		meta[k] = v
	}
	mb, _ := json.Marshal(meta)
	if err := q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: req.DecidedBy, ProjectID: uuid.NullUUID{UUID: req.ProjectID, Valid: true},
		Action: action, Target: pgtype.Text{String: req.ID.String(), Valid: true}, Metadata: mb,
	}); err != nil {
		return fmt.Errorf("write audit entry: %w", err)
	}
	return nil
}

func (s *Service) stage(name string) error {
	if s.afterStage == nil {
		return nil
	}
	return s.afterStage(name)
}
