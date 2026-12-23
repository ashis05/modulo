package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/configplan"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// onPush decides, per project, what one push leads to. Deciding is per
// project: roles are per project, so one push can build in one project, wait
// for approval in another and sync a file in a third. It runs inside the
// delivery's single transaction.
//
//   - A project connected to this repo and branch gets only a config_sync job,
//     which reads the file and decides.
//   - Any other project with apps on this repo and branch: a pusher with
//     deploy.approve there gets the builds as before; anyone else gets one
//     pending push request holding app_deploy items.
//
// A delivery that is not the newest push to its branch is skipped for each
// project (checked under that project's push lock), so an older commit never
// supersedes or overwrites a newer one however the deliveries are ordered.
func onPush(ctx context.Context, q *db.Queries, log logger, delivery db.GithubDelivery) error {
	e, err := ParsePush(delivery.Payload)
	if err != nil {
		return queue.Permanent(err)
	}
	branch, ok := e.Branch()
	if !ok {
		log.Info("push ignored (deleted branch, tag or empty)", "ref", e.Ref)
		return nil
	}
	if len(e.After) != 40 || strings.Trim(e.After, "0123456789abcdef") != "" {
		return queue.Permanent(fmt.Errorf("push has a bad commit sha"))
	}
	repoID := e.Repository.ID
	apps, err := q.AppsForPush(ctx, db.AppsForPushParams{RepoID: repoID, ProductionBranch: branch})
	if err != nil {
		return fmt.Errorf("find apps: %w", err)
	}
	var src *db.ConfigSource
	switch cs, err := q.ConfigSourceForPush(ctx, db.ConfigSourceForPushParams{RepoID: repoID, Branch: branch}); {
	case err == nil:
		src = &cs
	case !errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("find config source: %w", err)
	}

	byProject := map[uuid.UUID][]db.AppsForPushRow{}
	for _, a := range apps {
		byProject[a.ProjectID] = append(byProject[a.ProjectID], a)
	}
	if src != nil {
		byProject[src.ProjectID] = byProject[src.ProjectID] // present even with no apps
	}
	if len(byProject) == 0 {
		return nil
	}
	projects := make([]uuid.UUID, 0, len(byProject))
	for p := range byProject {
		projects = append(projects, p)
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].String() < projects[j].String() })

	var pusher *Pusher // resolved once, only when a project needs it
	who := func() (Pusher, error) {
		if pusher == nil {
			p, err := ResolvePusher(ctx, q, e)
			if err != nil {
				return Pusher{}, err
			}
			pusher = &p
		}
		return *pusher, nil
	}
	ref := "refs/heads/" + branch

	for _, project := range projects {
		if src != nil && project == src.ProjectID {
			payload, _ := json.Marshal(contracts.ConfigSyncPayload{
				ConfigSourceID: src.ID.String(), CommitSHA: e.After, DeliveryID: delivery.DeliveryID.String(),
			})
			if _, err := q.InsertJobForDatabaseIfNone(ctx, db.InsertJobForDatabaseIfNoneParams{
				Type: string(contracts.JobConfigSync), Payload: payload,
				ProjectID: uuid.NullUUID{UUID: project, Valid: true}, // a system job: no requester
			}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("queue config_sync: %w", err)
			}
			log.Info("config sync queued", "sha", e.After)
			continue
		}

		p, err := who()
		if err != nil {
			return err
		}
		can, err := CanApprove(ctx, q, p.User, project)
		if err != nil {
			return err
		}
		stale, err := LockAndCheckStale(ctx, q, project, repoID, branch, ref, delivery.ReceivedAt, delivery.DeliveryID)
		if err != nil {
			return err
		}
		if stale {
			log.Info("push skipped: a newer push to this branch exists", "sha", e.After)
			continue
		}
		if can {
			if err := buildNow(ctx, q, log, project, byProject[project], repoID, branch, e); err != nil {
				return err
			}
			continue
		}
		st, err := configplan.LoadState(ctx, q, project, repoID, branch, uuid.Nil)
		if err != nil {
			return err
		}
		plan := configplan.Build(nil, st)
		if len(plan.Items) == 0 {
			// Nothing to ask for, but this push is newer than any request still waiting.
			if err := SupersedePending(ctx, q, project, repoID, branch); err != nil {
				return err
			}
			continue
		}
		out, err := RecordPush(ctx, q, PushRecord{
			ProjectID: project, RepoID: repoID, Branch: branch, CommitSHA: e.After, Message: e.Message(),
			Pusher: p, Plan: plan, Decide: DecideWait,
		})
		if err != nil {
			return err
		}
		log.Info("push request", "outcome", out.String(), "sha", e.After)
	}
	return nil
}

// buildNow is the push path as it always was, for a pusher who may approve: one
// build per app, and a redelivery never makes a second one. A pending push
// request of the project, repo and branch is superseded: this push is newer.
func buildNow(ctx context.Context, q *db.Queries, log logger, project uuid.UUID, apps []db.AppsForPushRow, repoID int64, branch string, e PushEvent) error {
	// Pending and applying: an older commit an admin already approved must not be
	// built after this newer push and go live over it.
	if _, err := q.SupersedeOpenPush(ctx, db.SupersedeOpenPushParams{ProjectID: project, RepoID: pgtype.Int8{Int64: repoID, Valid: true}, Branch: pgtype.Text{String: branch, Valid: true}}); err != nil {
		return fmt.Errorf("supersede open push: %w", err)
	}
	for _, a := range apps {
		sha := pgtype.Text{String: e.After, Valid: true}
		exists, err := q.BuildExistsForSha(ctx, db.BuildExistsForShaParams{AppID: a.ID, CommitSha: sha})
		if err != nil {
			return fmt.Errorf("check existing build: %w", err)
		}
		if exists {
			// A redelivery or retry: this commit already has its build.
			log.Info("build already exists for commit", "app", a.Slug, "sha", e.After)
			continue
		}
		buildID, err := q.InsertBuild(ctx, db.InsertBuildParams{
			AppID: a.ID, CommitSha: sha, CommitMessage: e.Message(), Trigger: "push",
		})
		if err != nil {
			return fmt.Errorf("insert build: %w", err)
		}
		payload, _ := json.Marshal(contracts.BuildPayload{BuildID: buildID.String()})
		if _, err := q.InsertJob(ctx, db.InsertJobParams{
			Type: string(contracts.JobBuild), Payload: payload,
			ProjectID: uuid.NullUUID{UUID: a.ProjectID, Valid: true},
		}); err != nil {
			return fmt.Errorf("insert build job: %w", err)
		}
		log.Info("build queued", "app", a.Slug, "build_id", buildID.String(), "sha", e.After)
	}
	return nil
}

// SupersedePending replaces the pending push request of the project, repo and
// branch because a newer push has been decided. The caller holds the push lock
// (LockAndCheckStale) and has checked the push is not stale. It does not touch
// requests that are already applying or applied.
func SupersedePending(ctx context.Context, q *db.Queries, project uuid.UUID, repoID int64, branch string) error {
	if _, err := q.SupersedePendingPush(ctx, db.SupersedePendingPushParams{
		ProjectID: project, RepoID: pgtype.Int8{Int64: repoID, Valid: true}, Branch: pgtype.Text{String: branch, Valid: true},
	}); err != nil {
		return fmt.Errorf("supersede pending push: %w", err)
	}
	return nil
}

// LockAndCheckStale takes the push lock of the project, repo and branch (held to
// the end of the transaction) and then says whether a push newer than the given
// point (received_at, then delivery id; uuid.Nil for "after this time") has been
// received for the branch. Checking after the lock closes the race with a newer
// push being handled at the same moment: whichever holds the lock first, the
// older commit ends up skipped or superseded, never the other way round.
func LockAndCheckStale(ctx context.Context, q *db.Queries, project uuid.UUID, repoID int64, branch, ref string, receivedAt time.Time, deliveryID uuid.UUID) (bool, error) {
	if err := q.LockPushDecision(ctx, configplan.PushLockKey(project.String(), repoID, branch)); err != nil {
		return false, fmt.Errorf("lock push decision: %w", err)
	}
	newer, err := q.NewerPushDeliveryExists(ctx, db.NewerPushDeliveryExistsParams{
		RepoID: strconv.FormatInt(repoID, 10), Ref: ref, ReceivedAt: receivedAt, DeliveryID: deliveryID,
	})
	if err != nil {
		return false, fmt.Errorf("check newer push: %w", err)
	}
	return newer, nil
}

// Decide says what a recorded push request becomes.
type Decide int

const (
	// DecideWait: a pending request that a project admin approves.
	DecideWait Decide = iota
	// DecideApply: a request already decided by the pusher (an admin): status
	// applying, plus the change_apply job that runs as that admin.
	DecideApply
)

// PushRecord is one push to record as a change request. The caller already holds
// the push lock (LockAndCheckStale) and has checked the push is not stale.
type PushRecord struct {
	ProjectID      uuid.UUID
	RepoID         int64
	Branch         string
	CommitSHA      string
	Message        string
	ConfigSourceID uuid.NullUUID
	Pusher         Pusher
	Plan           configplan.Plan
	Decide         Decide
	// EventAt is when the event behind a config_sync was received; zero for a webhook
	// delivery (which is processed once). See RecordPush.
	EventAt time.Time
}

// PushOutcome is what RecordPush did.
type PushOutcome int

const (
	// PushDuplicate: this event already recorded its request (a re-run); nothing changed.
	PushDuplicate PushOutcome = iota
	// PushPending: a pending request was created.
	PushPending
	// PushApplying: a decided request and its change_apply job were created.
	PushApplying
	// PushBlocked: an admin's push whose plan has a problem; nothing was recorded or applied.
	PushBlocked
)

func (o PushOutcome) String() string {
	return [...]string{"duplicate", "pending", "applying", "blocked"}[o]
}

// RecordPush stores a push as a change request. It supersedes the project's
// pending push request for the repo and branch first (a newer push replaces it,
// whoever made it), then inserts the new one. The caller holds the push lock, so
// the partial unique index (one pending push per project, repo and branch) can
// not be hit by two pushes handled at once.
func RecordPush(ctx context.Context, q *db.Queries, r PushRecord) (PushOutcome, error) {
	// Dedupe on the event, not the commit. A github_event delivery is processed once
	// (its processed marker is set in the same transaction), so it needs no guard. A
	// config_sync job can re-run after its commit (the worker died before the job was
	// marked done): it passes the time its event was received, and a request for the
	// same commit and source made after that is its own earlier run.
	if !r.EventAt.IsZero() {
		exists, err := q.PushRequestSince(ctx, db.PushRequestSinceParams{
			ProjectID: r.ProjectID, RepoID: pgtype.Int8{Int64: r.RepoID, Valid: true},
			Branch: pgtype.Text{String: r.Branch, Valid: true}, CommitSha: pgtype.Text{String: r.CommitSHA, Valid: true},
			ConfigSourceID: r.ConfigSourceID, Since: r.EventAt,
		})
		if err != nil {
			return PushDuplicate, fmt.Errorf("check earlier run: %w", err)
		}
		if exists {
			return PushDuplicate, nil
		}
	}
	if r.Decide == DecideApply && r.Plan.HasProblem() {
		return PushBlocked, nil
	}
	if err := SupersedePending(ctx, q, r.ProjectID, r.RepoID, r.Branch); err != nil {
		return PushDuplicate, err
	}
	hash := r.Plan.Hash(r.CommitSHA)
	status := "pending"
	var decidedBy uuid.NullUUID
	if r.Decide == DecideApply {
		status, decidedBy = "applying", r.Pusher.User
	}
	var ghID pgtype.Int8
	var login pgtype.Text
	if r.Pusher.GithubID > 0 {
		ghID = pgtype.Int8{Int64: r.Pusher.GithubID, Valid: true}
	}
	if r.Pusher.Login != "" {
		login = pgtype.Text{String: truncate(r.Pusher.Login, 100), Valid: true}
	}
	id, err := q.InsertPushRequest(ctx, db.InsertPushRequestParams{
		ProjectID: r.ProjectID, Status: status, RepoID: pgtype.Int8{Int64: r.RepoID, Valid: true},
		Branch: pgtype.Text{String: r.Branch, Valid: true}, ConfigSourceID: r.ConfigSourceID,
		CommitSha: pgtype.Text{String: r.CommitSHA, Valid: true}, CommitMessage: r.Message,
		RequestedBy: r.Pusher.User, PusherGithubID: ghID, PusherLogin: login,
		Plan: r.Plan.JSON(), PlanHash: hash, DecidedBy: decidedBy,
	})
	if err != nil {
		return PushDuplicate, fmt.Errorf("insert push request: %w", err)
	}
	action, out := "change.requested", PushPending
	if r.Decide == DecideApply {
		action, out = "change.auto_approved", PushApplying
		payload, _ := json.Marshal(contracts.ChangeApplyPayload{RequestID: id.String(), PlanHash: hash})
		if _, err := q.InsertJob(ctx, db.InsertJobParams{
			Type: string(contracts.JobChangeApply), Payload: payload,
			ProjectID: uuid.NullUUID{UUID: r.ProjectID, Valid: true}, RequestedBy: r.Pusher.User,
		}); err != nil {
			return PushDuplicate, fmt.Errorf("insert change_apply job: %w", err)
		}
	}
	meta, _ := json.Marshal(map[string]any{
		"request_id": id.String(), "kind": "push", "commit_sha": r.CommitSHA, "branch": r.Branch,
		"repo_id": r.RepoID, "pusher_login": r.Pusher.Login, "plan_items": len(r.Plan.Items),
	})
	if err := q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: r.Pusher.User, ProjectID: uuid.NullUUID{UUID: r.ProjectID, Valid: true},
		Action: action, Target: pgtype.Text{String: r.CommitSHA[:7], Valid: true}, Metadata: meta,
	}); err != nil {
		return PushDuplicate, fmt.Errorf("write audit entry: %w", err)
	}
	return out, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
