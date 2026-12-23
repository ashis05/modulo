package releasectl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Snapshots is the part of snapshot.Manager a restore uses.
type Snapshots interface {
	TakeForRestore(ctx context.Context, runID, appID, databaseID uuid.UUID) (snapshot.Result, error)
	Open(ctx context.Context, id uuid.UUID) (*snapshot.Opened, error)
}

// Service runs release_rollback and release_restore jobs.
type Service struct {
	d     deps.Deps
	Snaps Snapshots
	// Env loads an app's env the way a deploy does (the sealed variables plus the
	// database links). The same value the deploy runtime uses.
	Env deploy.EnvLoader

	// Knobs, zero means the default. Tests shorten them.
	RestoreDeadline time.Duration // the pg_restore helper (default 30 minutes)
	ConnWait        time.Duration // how long to wait for sessions to end (default 30 s)
	ConnPoll        time.Duration // between checks (default 1 s)
	StopTimeout     time.Duration // grace before an app container is killed (default 20 s)
	StartWait       time.Duration // how long a started app has to be running (default 30 s)
	log             *slog.Logger
}

// New builds the service. Snaps and Env are set by the caller (handlers).
func New(d deps.Deps) *Service {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	return &Service{d: d, log: log}
}

func orDefault(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

// action is one claimed release_runs row and everything its handler needs.
type action struct {
	s    *Service
	job  db.Job
	run  db.ReleaseRun
	app  db.GetAppReleaseRow
	sink *logsink.Sink
	// extra is what the audit row says besides the result.
	extra map[string]any
}

// begin validates the job against its row, claims the row and opens the log. It
// returns (nil, nil) when there is nothing to do: the row is gone, or already
// claimed (a replayed job runs once). A Permanent error means the job does not
// match its row; the row is left alone.
func (s *Service) begin(ctx context.Context, job db.Job, want contracts.ReleaseRunKind) (*action, error) {
	var p struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return nil, queue.Permanent(fmt.Errorf("%s: bad payload", job.Type))
	}
	id, err := uuid.Parse(p.RunID)
	if err != nil {
		return nil, queue.Permanent(fmt.Errorf("%s: bad run id", job.Type))
	}
	if !job.RequestedBy.Valid || !job.ProjectID.Valid {
		if job.ProjectID.Valid {
			// Free the app's one-action slot: nobody can be checked against this row.
			c, cancel := bg(ctx, 10*time.Second)
			_, _ = s.d.Q.FailQueuedReleaseActionNoRequester(c, db.FailQueuedReleaseActionNoRequesterParams{
				ID: id, ProjectID: job.ProjectID.UUID,
				ErrorCode: pgtype.Text{String: contracts.ReleaseErrNotAllowed, Valid: true},
			})
			cancel()
		}
		return nil, queue.Permanent(fmt.Errorf("%s has no requester or project", job.Type))
	}
	run, err := s.d.Q.GetReleaseRun(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.Warn("release action for a run that no longer exists", "run_id", id)
		return nil, nil // the app or project was deleted meanwhile
	}
	if err != nil {
		return nil, fmt.Errorf("load release run: %w", err)
	}
	// The row must be the one this job is for. Anything else leaves it untouched.
	if run.Kind != string(want) {
		return nil, queue.Permanent(fmt.Errorf("%s: the run is a %s run", job.Type, run.Kind))
	}
	if run.ProjectID != job.ProjectID.UUID {
		return nil, queue.Permanent(fmt.Errorf("%s: the run is in another project", job.Type))
	}
	if !run.RequestedBy.Valid || run.RequestedBy.UUID != job.RequestedBy.UUID {
		return nil, queue.Permanent(fmt.Errorf("%s: the run was not requested by the job's requester", job.Type))
	}
	app, err := s.d.Q.GetAppRelease(ctx, run.AppID)
	if err != nil || app.ProjectID != run.ProjectID {
		return nil, queue.Permanent(fmt.Errorf("%s: the run's app is not in the job's project", job.Type))
	}
	n, err := s.d.Q.ClaimReleaseAction(ctx, run.ID)
	if err != nil {
		return nil, fmt.Errorf("claim release run: %w", err)
	}
	if n == 0 {
		s.log.Info("release action already claimed or finished, nothing to do", "run_id", run.ID, "status", run.Status)
		return nil, nil
	}
	a := &action{s: s, job: job, run: run, app: app, extra: map[string]any{}}
	a.sink = logsink.New(logStore{pool: s.d.Pool}, run.ID, logsink.Options{Log: s.log})
	a.sink.AddSecret(s.d.Config.RegistryPassword.Value())
	return a, nil
}

// allowed re-checks, now, that the requester passes the sign-in gate and has
// deploy.approve in the run's project. The queue checked too;
// this is the handler's own check against the row.
func (a *action) allowed(ctx context.Context) (bool, error) {
	q := a.s.d.Q
	uid := a.run.RequestedBy.UUID
	access, err := authz.CheckSignIn(ctx, q, uid)
	if err != nil {
		return false, err
	}
	if access != authz.AccessAllowed {
		return false, nil
	}
	isAdmin, err := q.IsPlatformAdmin(ctx, uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check platform admin: %w", err)
	}
	role := ""
	m, err := q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: a.run.ProjectID, UserID: uid})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return false, fmt.Errorf("check membership: %w", err)
	default:
		role = m.Role
	}
	return authz.Allowed(role, isAdmin, "deploy.approve"), nil
}

// bg is a context that survives cancellation, for cleanup and the final write.
func bg(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// finish closes the log (so every line is stored before the status is final),
// then the row, then writes the audit entry. status is one of the ReleaseRunStatus
// values and code a fixed error code ("" on success). Never output.
func (a *action) finish(ctx context.Context, status contracts.ReleaseRunStatus, exit *int, code string) {
	c, cancel := bg(ctx, 30*time.Second)
	defer cancel()
	if err := a.sink.Close(); err != nil {
		a.s.log.Warn("writing the release log failed", "run_id", a.run.ID)
	}
	fp := db.FinishReleaseRunParams{ID: a.run.ID, Status: string(status)}
	if exit != nil {
		fp.ExitCode = pgtype.Int4{Int32: int32(*exit), Valid: true}
	}
	if code != "" {
		fp.ErrorCode = pgtype.Text{String: code, Valid: true}
	}
	if _, err := a.s.d.Q.FinishReleaseRun(c, fp); err != nil {
		a.s.log.Warn("closing the release run failed", "run_id", a.run.ID, "err", err)
	}
	_ = logStore{pool: a.s.d.Pool}.Notify(c, a.run.ID)

	action := "release.rollback"
	if a.run.Kind == string(contracts.ReleaseKindRestore) {
		action = "release.restore"
	}
	meta := map[string]any{"app": a.app.Slug, "run_id": a.run.ID.String(), "result": string(status)}
	if code != "" {
		meta["error_code"] = code
	}
	if a.run.ChangeRequestID.Valid {
		meta["change_request_id"] = a.run.ChangeRequestID.UUID.String()
	}
	for k, v := range a.extra {
		meta[k] = v
	}
	mb, _ := json.Marshal(meta)
	if err := a.s.d.Q.InsertAudit(c, db.InsertAuditParams{
		ActorID: a.run.RequestedBy, ProjectID: uuid.NullUUID{UUID: a.run.ProjectID, Valid: true},
		Action: action, Target: pgtype.Text{String: a.app.Slug, Valid: true}, Metadata: mb,
	}); err != nil {
		a.s.log.Warn("audit of a release action failed", "run_id", a.run.ID)
	}
}

// lockApps takes the deploy lock of each app, in the order given (callers pass
// them sorted, so two actions cannot deadlock), and checks that none has a deploy
// queued or running. It returns false (busy) when any lock is held or a deploy is
// waiting. unlock releases them all.
func (a *action) lockApps(ctx context.Context, ids []uuid.UUID) (lctx context.Context, unlock func(), ok bool, err error) {
	var unlocks []func()
	unlock = func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}
	lctx = ctx
	for _, id := range ids {
		c, u, got, lerr := keylock.TryLock(lctx, a.s.d.Pool, "deploy:"+id.String())
		if lerr != nil {
			unlock()
			return ctx, func() {}, false, lerr
		}
		if !got {
			unlock()
			return ctx, func() {}, false, nil
		}
		unlocks = append(unlocks, u)
		lctx = c
		active, aerr := a.s.d.Q.ActiveDeploymentExistsForApp(lctx, id)
		if aerr != nil {
			unlock()
			return ctx, func() {}, false, aerr
		}
		if active {
			unlock()
			return ctx, func() {}, false, nil
		}
	}
	return lctx, unlock, true, nil
}

func sortUUIDs(ids []uuid.UUID) {
	sort.Slice(ids, func(i, j int) bool { return bytes.Compare(ids[i][:], ids[j][:]) < 0 })
}
