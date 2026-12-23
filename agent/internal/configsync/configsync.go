// Package configsync is the config_sync job: read modulo.yml at
// a pushed commit of a connected repo, record what was found on the config
// source, and decide what the push leads to for the source's project.
//
// The file is read through the same checkout (build.Clone) and safe-open code
// (moduloyml.Open) as a build, so symlinks and special files stay refused. The
// decision: an invalid file builds nothing; a member
// gets one pending push request; an admin gets a request already decided by them
// and a change_apply job that runs as them. Everything after the read is one
// transaction under the project's push lock.
package configsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/build"
	"github.com/ashis05/modulo/agent/internal/configplan"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/events"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// maxProblemLines is the CHECK on config_sources.problems.
const maxProblemLines = 20

// ErrBranchMoved says the commit could not be fetched because the branch has
// moved on: the job has nothing to do (a newer push has its own sync).
var ErrBranchMoved = build.ErrBranchMoved

// ErrUnreachable is a handled failure to read the repository (access removed,
// repository gone). It is recorded on the source and is not retried.
var ErrUnreachable = errors.New("modulo cannot read this repository (the GitHub App access was removed, or the repository is gone)")

// Handler is the config_sync job.
type Handler struct {
	d   deps.Deps
	log *slog.Logger
	// Read puts the repository at sha into a fresh directory and returns it with
	// a cleanup. Tests replace it; the default clones through GitHub.
	Read func(ctx context.Context, repo db.GetRepoForSyncRow, branch, sha string) (dir string, cleanup func(), err error)
	// GitBase is the git host, https://github.com.
	GitBase string
}

// New returns the production handler.
func New(d deps.Deps) *Handler {
	h := &Handler{d: d, log: d.Log, GitBase: "https://github.com"}
	if h.log == nil {
		h.log = slog.Default()
	}
	h.Read = h.clone
	return h
}

func (h *Handler) clone(ctx context.Context, repo db.GetRepoForSyncRow, branch, sha string) (string, func(), error) {
	name := repo.FullName
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	tok, err := h.d.GitHub.InstallationToken(ctx, repo.InstallationID, name)
	if err != nil {
		if errors.Is(err, github.ErrNotFound) {
			return "", nil, ErrUnreachable
		}
		return "", nil, fmt.Errorf("installation token: %w", err)
	}
	defer tok.Zero()
	tmp, err := os.MkdirTemp(h.d.Config.WorkDir, "sync-")
	if err != nil {
		return "", nil, fmt.Errorf("make work dir: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	src := filepath.Join(tmp, "src")
	err = build.Clone(ctx, build.CloneParams{
		URL: h.GitBase + "/" + repo.FullName + ".git", Branch: branch, SHA: sha, Dir: src, Token: tok.Value(),
	})
	switch {
	case err == nil:
		return src, cleanup, nil
	case errors.Is(err, build.ErrRepoAccess):
		cleanup()
		return "", nil, ErrUnreachable
	default:
		cleanup()
		return "", nil, err
	}
}

// Handle is the queue.Handler.
func (h *Handler) Handle(ctx context.Context, job db.Job) error {
	var p contracts.ConfigSyncPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(fmt.Errorf("bad config_sync payload: %w", err))
	}
	sourceID, err := uuid.Parse(p.ConfigSourceID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("bad config source id in payload: %w", err))
	}
	if len(p.CommitSHA) != 40 || strings.Trim(p.CommitSHA, "0123456789abcdef") != "" {
		return queue.Permanent(errors.New("bad commit sha in payload"))
	}
	var deliveryID uuid.UUID
	if p.DeliveryID != "" {
		if deliveryID, err = uuid.Parse(p.DeliveryID); err != nil {
			return queue.Permanent(fmt.Errorf("bad delivery id in payload: %w", err))
		}
	}
	// A system job has no requester: refuse one (the queue also does).
	if job.RequestedBy.Valid {
		return queue.Permanent(errors.New("config_sync is a system job and takes no requester"))
	}
	log := h.log.With("config_source", sourceID.String(), "sha", p.CommitSHA)

	q := h.d.Q
	src, err := q.GetConfigSource(ctx, sourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		log.Info("config source is gone; nothing to sync")
		return nil
	}
	if err != nil {
		return fmt.Errorf("load config source: %w", err)
	}
	if src.ProjectID != job.ProjectID.UUID {
		return queue.Permanent(errors.New("config source does not belong to the job's project"))
	}
	ref := "refs/heads/" + src.Branch
	var reference time.Time
	if deliveryID != uuid.Nil {
		d, err := q.GetDelivery(ctx, deliveryID)
		if errors.Is(err, pgx.ErrNoRows) {
			return queue.Permanent(fmt.Errorf("delivery %s not found", deliveryID))
		}
		if err != nil {
			return fmt.Errorf("load delivery: %w", err)
		}
		reference = d.ReceivedAt
	} else {
		reference = job.CreatedAt
	}

	// Cheap early exit before the clone; checked again under the lock below.
	if newer, err := q.NewerPushDeliveryExists(ctx, db.NewerPushDeliveryExistsParams{
		RepoID: strconv.FormatInt(src.RepoID, 10), Ref: ref, ReceivedAt: reference, DeliveryID: deliveryID,
	}); err != nil {
		return fmt.Errorf("check newer push: %w", err)
	} else if newer {
		log.Info("config sync skipped: a newer push to this branch exists")
		return nil
	}

	repo, err := q.GetRepoForSync(ctx, src.RepoID)
	if err != nil {
		return fmt.Errorf("load repo: %w", err)
	}
	if repo.SuspendedAt != nil {
		log.Info("config sync skipped: the installation is suspended")
		return nil
	}

	found, err := h.readFile(ctx, repo, src.Branch, p.CommitSHA)
	switch {
	case errors.Is(err, ErrBranchMoved):
		log.Info("config sync skipped: the branch moved past this commit")
		return nil
	case errors.Is(err, ErrUnreachable):
		found = result{status: contracts.ConfigInvalid, problems: []string{ErrUnreachable.Error()}}
	case err != nil:
		return err
	}

	return h.decide(ctx, log, job, src, p, deliveryID, reference, ref, found)
}

// result is what reading the file found.
type result struct {
	status   contracts.ConfigSourceStatus
	problems []string
	spec     *moduloyml.SpecV2 // set only for a valid version 2 file
	v1       bool
}

// readFile reads modulo.yml at the repository root of the commit.
func (h *Handler) readFile(ctx context.Context, repo db.GetRepoForSyncRow, branch, sha string) (result, error) {
	dir, cleanup, err := h.Read(ctx, repo, branch, sha)
	if err != nil {
		return result{}, err
	}
	if cleanup != nil {
		defer cleanup()
	}
	f, found, err := moduloyml.Open(dir, "")
	if errors.Is(err, moduloyml.ErrNotFound) {
		return result{status: contracts.ConfigMissing}, nil
	}
	if err != nil {
		name := found.Name
		if name == "" {
			name = moduloyml.FileName
		}
		line, _, _ := strings.Cut(err.Error(), "\n")
		return result{status: contracts.ConfigInvalid, problems: []string{name + ": " + strings.TrimPrefix(line, "moduloyml: ")}}, nil
	}
	defer f.Close()
	file, problems := moduloyml.ParseFile(f, dbmgr.YmlOffered(), moduloyml.FileName)
	if len(problems) > 0 {
		out := make([]string, 0, len(problems))
		for _, pr := range problems {
			out = append(out, pr.String())
		}
		return result{status: contracts.ConfigInvalid, problems: out}, nil
	}
	if file.V2 != nil {
		return result{status: contracts.ConfigOK, spec: file.V2}, nil
	}
	// Version 1 is not a version 2 spec: the apps deploy and the build reads it as before.
	return result{
		status: contracts.ConfigMissing, v1: true,
		problems: []string{moduloyml.FileName + " is version 1: apps are not managed from it. Its databases are read during each build."},
	}, nil
}

func (h *Handler) decide(ctx context.Context, log *slog.Logger, job db.Job, src db.ConfigSource, p contracts.ConfigSyncPayload,
	deliveryID uuid.UUID, reference time.Time, ref string, found result) (err error) {
	tx, err := h.d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := h.d.Q.WithTx(tx)

	stale, err := events.LockAndCheckStale(ctx, q, src.ProjectID, src.RepoID, src.Branch, ref, reference, deliveryID)
	if err != nil {
		return err
	}
	if stale {
		log.Info("config sync skipped: a newer push to this branch exists")
		return nil
	}
	// The source may have been disconnected or moved while the file was read.
	cur, err := q.GetConfigSource(ctx, src.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reload config source: %w", err)
	}
	if cur.Branch != src.Branch || cur.RepoID != src.RepoID {
		return nil
	}

	// Who made the push. The role is resolved here, not only in the webhook step.
	var who events.Pusher
	var pushMessage string
	if deliveryID != uuid.Nil {
		d, err := q.GetDelivery(ctx, deliveryID)
		if err != nil {
			return fmt.Errorf("load delivery: %w", err)
		}
		e, err := events.ParsePush(d.Payload)
		if err != nil {
			return queue.Permanent(err)
		}
		if e.After != p.CommitSHA {
			return queue.Permanent(errors.New("the delivery's commit is not the job's commit"))
		}
		if who, err = events.ResolvePusher(ctx, q, e); err != nil {
			return err
		}
		pushMessage = e.Message()
	} else {
		// A repo just connected in the panel: the person is whoever connected it.
		who = events.Pusher{User: cur.ConnectedBy}
	}

	problemsJSON := func(lines []string) []byte {
		if len(lines) > maxProblemLines {
			lines = append(lines[:maxProblemLines-1:maxProblemLines-1], fmt.Sprintf("... and %d more", len(lines)-maxProblemLines+1))
		}
		out := make([]string, len(lines))
		for i, l := range lines {
			if len(l) > 400 {
				l = l[:400]
			}
			out[i] = l
		}
		b, _ := json.Marshal(out)
		return b
	}
	record := func(status contracts.ConfigSourceStatus, lines []string) error {
		if _, err := q.RecordConfigSync(ctx, db.RecordConfigSyncParams{
			ID: cur.ID, Status: string(status), Problems: problemsJSON(lines), CommitSha: p.CommitSHA,
		}); err != nil {
			return fmt.Errorf("record config sync: %w", err)
		}
		return nil
	}
	audit := func(action string, meta map[string]any) error {
		meta["commit_sha"] = p.CommitSHA
		mb, _ := json.Marshal(meta)
		return q.InsertAudit(ctx, db.InsertAuditParams{
			ActorID: who.User, ProjectID: uuid.NullUUID{UUID: cur.ProjectID, Valid: true},
			Action: action, Target: pgtype.Text{String: p.CommitSHA[:7], Valid: true}, Metadata: mb,
		})
	}

	if found.status == contracts.ConfigInvalid {
		// Record the problems and build nothing.
		if err := record(found.status, found.problems); err != nil {
			return err
		}
		if err := audit("config.invalid", map[string]any{"problems": len(found.problems)}); err != nil {
			return fmt.Errorf("write audit entry: %w", err)
		}
		// A newer push, even a broken one, replaces a request still waiting for an older commit.
		if err := events.SupersedePending(ctx, q, cur.ProjectID, cur.RepoID, cur.Branch); err != nil {
			return err
		}
		log.Info("modulo.yml is invalid; nothing built", "problems", len(found.problems))
		return commit(ctx, tx)
	}
	if err := record(found.status, found.problems); err != nil {
		return err
	}

	st, err := configplan.LoadState(ctx, q, cur.ProjectID, cur.RepoID, cur.Branch, cur.ID)
	if err != nil {
		return err
	}
	st.FileVersion1 = found.v1
	plan := configplan.Build(found.spec, st)
	if len(plan.Items) == 0 {
		// No file, no apps: nothing to decide, but a request waiting for an older commit is out of date.
		if err := events.SupersedePending(ctx, q, cur.ProjectID, cur.RepoID, cur.Branch); err != nil {
			return err
		}
		return commit(ctx, tx)
	}

	can, err := events.CanApprove(ctx, q, who.User, cur.ProjectID)
	if err != nil {
		return err
	}
	decide := events.DecideWait
	if can {
		decide = events.DecideApply
	}
	out, err := events.RecordPush(ctx, q, events.PushRecord{
		ProjectID: cur.ProjectID, RepoID: cur.RepoID, Branch: cur.Branch, CommitSHA: p.CommitSHA, Message: pushMessage,
		ConfigSourceID: uuid.NullUUID{UUID: cur.ID, Valid: true}, Pusher: who, Plan: plan, Decide: decide, EventAt: reference,
	})
	if err != nil {
		return err
	}
	if out == events.PushBlocked {
		// An admin's push is not applied while the plan has a problem: say why on the source.
		if _, err := q.SetConfigSourceProblems(ctx, db.SetConfigSourceProblemsParams{
			ID: cur.ID, Status: string(contracts.ConfigInvalid), Problems: problemsJSON(plan.Problems()),
		}); err != nil {
			return fmt.Errorf("record plan problems: %w", err)
		}
		if err := audit("config.blocked", map[string]any{"problems": len(plan.Problems())}); err != nil {
			return fmt.Errorf("write audit entry: %w", err)
		}
	}
	log.Info("config sync decided", "outcome", out.String(), "status", string(found.status))
	return commit(ctx, tx)
}

func commit(ctx context.Context, tx pgx.Tx) error {
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
