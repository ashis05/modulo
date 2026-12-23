// Package build runs the build job: installation token, clone,
// mode detection, BuildKit build and push, commit statuses, live log.
//
// Handled results (bad Dockerfile, timeout, branch moved, repo access gone)
// are written to the build row and the handler returns nil. Only
// infrastructure faults (database, BuildKit down, network) return an error,
// which the queue retries. A cancelled parent context means shutdown: the
// handler returns without finishing the build, so the job is requeued and the
// build starts again from a clean slate.
package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/imgcheck"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// errStopped is the cancellation cause of a build someone asked to stop. It is
// distinct from a timeout (context.DeadlineExceeded) and from the agent's own
// context ending (shutdown or a lost heartbeat).
var errStopped = errors.New("build stopped on request")

// stopMessage is the last log line and the error text of a stopped build.
const stopMessage = "Build stopped"

// stopPollEvery is how often a running build looks for a stop request.
const stopPollEvery = 2 * time.Second

// ErrBuildKitDown wraps failures to reach the BuildKit daemon.
var ErrBuildKitDown = errors.New("cannot reach buildkitd")

// hooks are the parts that touch the outside world, so tests can replace them.
type hooks struct {
	Clone   func(ctx context.Context, p CloneParams) error
	Prepare func(ctx context.Context, bin, contextDir, planOut string, sink *logsink.Sink) error
	Solve   func(ctx context.Context, p SolveParams) error
	// CheckImage refuses an image whose config is too large (nil only in tests).
	CheckImage func(ctx context.Context, ref string) error
	Store      logsink.Store
}

type handler struct {
	d       deps.Deps
	h       hooks
	gitBase string // https://github.com
	sinkOpt logsink.Options
	log     *slog.Logger
	// stopPoll is how often to look for a stop request (tests shorten it).
	stopPoll time.Duration
}

// Handler returns the handler registered for the "build" job type.
func Handler(d deps.Deps) queue.Handler {
	h := &handler{
		d:       d,
		h:       hooks{Clone: Clone, Prepare: Prepare, Solve: Solve, CheckImage: imgcheck.ForConfig(d.Config).CheckOnly, Store: logsink.PgStore{Pool: d.Pool}},
		gitBase: "https://github.com",
		log:     d.Log,

		stopPoll: stopPollEvery,
	}
	return h.run
}

// outcome is a build's handled result.
type outcome struct {
	status   contracts.BuildStatus
	mode     contracts.BuildMode
	imageRef string
	msg      string // short plain-English reason for a non-success
	next     afterBuild
}

// afterBuild is what a successful build leads to.
type afterBuild int

const (
	// nothingNext: the build did not succeed, so nothing follows.
	nothingNext afterBuild = iota
	// deployQueued: a deployment and its job were created with the build result.
	deployQueued
	// appDeleting: the app is being deleted, so no deployment was created.
	appDeleting
)

// finishBuild records the build result. For a successful build of an active
// app, the same transaction creates the deployment and its deploy job, so a build
// is never marked succeeded without its deployment queued. A failed or
// timed-out build creates nothing: the old version keeps serving.
func (h *handler) finishBuild(ctx context.Context, row db.GetBuildWithAppRow, out outcome) (outcome, error) {
	tx, err := h.d.Pool.Begin(ctx)
	if err != nil {
		return out, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := h.d.Q.WithTx(tx)
	// Lock the row first. The panel's stop request locks it too, so exactly one
	// of "stop" and "finish" comes first. A stop that got in first wins: the
	// build ends as cancelled and no deployment is queued.
	lock, err := q.LockBuildForFinish(ctx, row.BuildID)
	if err != nil {
		return out, fmt.Errorf("lock build: %w", err)
	}
	if lock.Status != string(contracts.BuildQueued) && lock.Status != string(contracts.BuildRunning) {
		// Already finished (cancelled by the panel while queued): leave it be.
		out.status = contracts.BuildStatus(lock.Status)
		return out, nil
	}
	if lock.CancelRequested && out.status != contracts.BuildCancelled {
		if err := q.InsertBuildLogLine(ctx, db.InsertBuildLogLineParams{BuildID: row.BuildID, Line: stopMessage}); err != nil {
			return out, fmt.Errorf("log stop: %w", err)
		}
		out = outcome{status: contracts.BuildCancelled, mode: out.mode, msg: stopMessage}
	}
	err = q.FinishBuild(ctx, db.FinishBuildParams{
		ID: row.BuildID, Status: string(out.status),
		Mode:     pgtype.Text{String: string(out.mode), Valid: out.mode != ""},
		ImageRef: pgtype.Text{String: out.imageRef, Valid: out.imageRef != ""},
		Error:    pgtype.Text{String: out.msg, Valid: out.msg != ""},
	})
	if err != nil {
		return out, err
	}
	next := nothingNext
	if out.status == contracts.BuildSucceeded {
		app, err := q.GetApp(ctx, row.AppID)
		if err != nil {
			return out, fmt.Errorf("load app: %w", err)
		}
		if app.Status != string(contracts.AppActive) {
			next = appDeleting
		} else {
			// Re-read the build: a manual build learns its sha and message during the run.
			b, err := q.GetBuildWithApp(ctx, row.BuildID)
			if err != nil {
				return out, fmt.Errorf("re-read build: %w", err)
			}
			trigger := contracts.DeployTriggerManual
			if b.Trigger == "push" {
				trigger = contracts.DeployTriggerPush
			}
			depID, err := q.InsertDeployment(ctx, db.InsertDeploymentParams{
				AppID: row.AppID, BuildID: row.BuildID, Trigger: string(trigger), ImageRef: out.imageRef,
				CommitSha: b.CommitSha, CommitMessage: b.CommitMessage.String, RequestedBy: row.RequestedBy,
			})
			if err != nil {
				return out, fmt.Errorf("create deployment: %w", err)
			}
			payload, _ := json.Marshal(contracts.DeployPayload{DeploymentID: depID.String()})
			if _, err := q.InsertJob(ctx, db.InsertJobParams{
				Type: string(contracts.JobDeploy), Payload: payload,
				ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true}, RequestedBy: row.RequestedBy,
			}); err != nil {
				return out, fmt.Errorf("queue deploy job: %w", err)
			}
			next = deployQueued
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return out, fmt.Errorf("commit: %w", err)
	}
	out.next = next
	return out, nil
}

func (h *handler) run(ctx context.Context, job db.Job) error {
	// Pushes need the registry, so registry GC waits for this build (and holds back new ones).
	defer h.d.Gate.Shared()()
	var p contracts.BuildPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(fmt.Errorf("bad build payload: %w", err))
	}
	buildID, err := uuid.Parse(p.BuildID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("bad build id in payload: %w", err))
	}
	q := h.d.Q
	row, err := q.GetBuildWithApp(ctx, buildID)
	if errors.Is(err, pgx.ErrNoRows) {
		h.log.Warn("build job for a build that no longer exists", "build_id", buildID)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load build: %w", err)
	}
	switch contracts.BuildStatus(row.Status) {
	case contracts.BuildSucceeded, contracts.BuildFailed, contracts.BuildCancelled, contracts.BuildTimedOut:
		return nil // finished or cancelled while queued
	}
	if row.CancelRequestedAt != nil {
		// A stop was asked for before this run (a restart, a retry or a reaped
		// job): end the build as cancelled; never start it again.
		return h.finishStopped(ctx, row)
	}
	// Clean slate: a retried job starts the build again, log included.
	if err := q.ResetBuildToQueued(ctx, buildID); err != nil {
		return fmt.Errorf("reset build: %w", err)
	}
	if err := q.DeleteBuildLogLines(ctx, buildID); err != nil {
		return fmt.Errorf("clear old log: %w", err)
	}
	started, err := q.StartBuild(ctx, buildID)
	if err != nil {
		return fmt.Errorf("start build: %w", err)
	}
	if started == 0 {
		// Stopped or finished between the load and the start: do not build.
		now, err := q.GetBuildWithApp(ctx, buildID)
		if err != nil {
			return fmt.Errorf("re-load build: %w", err)
		}
		if now.CancelRequestedAt != nil {
			return h.finishStopped(ctx, now)
		}
		return nil
	}

	sink := logsink.New(h.h.Store, buildID, logsink.Options{Log: h.log})
	defer func() { _ = sink.Close() }() // idempotent; covers panics and early returns
	r := &runState{h: h, row: row, buildID: buildID, sink: sink, started: time.Now()}
	defer r.cleanup()

	// Three distinct ways the build context ends: the agent's own context
	// (shutdown, lost heartbeat), the timeout, and a stop request (errStopped).
	stopCtx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	buildCtx, cancel := context.WithTimeout(stopCtx, h.d.Config.BuildTimeout)
	defer cancel()
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		h.watchStop(buildCtx, buildID, func() { stop(errStopped) })
	}()
	out, infraErr := r.execute(buildCtx)
	cancel()
	<-watched

	switch {
	case ctx.Err() != nil:
		// Shutdown or lost heartbeat, not a timeout: leave the row for the retry.
		_ = sink.Close()
		return ctx.Err()
	case errors.Is(context.Cause(stopCtx), errStopped):
		out = outcome{status: contracts.BuildCancelled, mode: r.mode, msg: stopMessage}
		sink.Write(stopMessage)
		infraErr = nil
	case errors.Is(buildCtx.Err(), context.DeadlineExceeded):
		out = outcome{status: contracts.BuildTimedOut, mode: r.mode,
			msg: "Build stopped after " + humanDuration(h.d.Config.BuildTimeout)}
		sink.Write(out.msg)
		infraErr = nil
	case infraErr != nil:
		sink.Writef("Build interrupted by an internal error; it will be retried")
		_ = sink.Close()
		return infraErr
	}

	// Flush the log, then mark the build finished, then tell followers once more.
	if err := sink.Close(); err != nil {
		return fmt.Errorf("write build log: %w", err)
	}
	dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer dbCancel()
	out, err = h.finishBuild(dbCtx, row, out)
	if err != nil {
		return fmt.Errorf("finish build: %w", err)
	}
	if err := h.h.Store.Notify(dbCtx, buildID); err != nil {
		h.log.Warn("final build_logs notify failed", "build_id", buildID, "err", err)
	}
	r.finalStatus(dbCtx, out)
	h.log.Info("build finished", "build_id", buildID, "status", out.status, "mode", out.mode,
		"duration", time.Since(r.started).Round(time.Second).String())
	return nil
}

// watchStop polls the stop flag until ctx ends and calls stop once when it is
// set. A failed poll is logged and tried again; it is never taken as a stop.
func (h *handler) watchStop(ctx context.Context, id uuid.UUID, stop func()) {
	every := h.stopPoll
	if every <= 0 {
		every = stopPollEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			requested, err := h.d.Q.BuildCancelRequested(ctx, id)
			if err != nil {
				if ctx.Err() == nil {
					h.log.Warn("stop check failed, will retry", "build_id", id, "err", err)
				}
				continue
			}
			if requested {
				stop()
				return
			}
		}
	}
}

// finishStopped ends a build that was stopped before (or as) it started. The
// log keeps what is there and gets a last line.
func (h *handler) finishStopped(ctx context.Context, row db.GetBuildWithAppRow) error {
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := h.d.Q.InsertBuildLogLine(dbCtx, db.InsertBuildLogLineParams{BuildID: row.BuildID, Line: stopMessage}); err != nil {
		return fmt.Errorf("log stop: %w", err)
	}
	out, err := h.finishBuild(dbCtx, row, outcome{status: contracts.BuildCancelled, msg: stopMessage})
	if err != nil {
		return fmt.Errorf("finish stopped build: %w", err)
	}
	if err := h.h.Store.Notify(dbCtx, row.BuildID); err != nil {
		h.log.Warn("final build_logs notify failed", "build_id", row.BuildID, "err", err)
	}
	r := &runState{h: h, row: row, buildID: row.BuildID, sha: row.CommitSha.String, started: time.Now()}
	r.finalStatus(dbCtx, out)
	h.log.Info("build stopped", "build_id", row.BuildID)
	return nil
}

// runState is one build's working state.
type runState struct {
	h       *handler
	row     db.GetBuildWithAppRow
	buildID uuid.UUID
	sink    *logsink.Sink
	started time.Time

	tok  github.Token
	sha  string
	mode contracts.BuildMode
	tmp  string
}

// cleanup runs on every path: success, failure, timeout, panic.
func (r *runState) cleanup() {
	r.tok.Zero()
	if r.tmp != "" {
		if err := os.RemoveAll(r.tmp); err != nil {
			r.h.log.Warn("remove build dir", "dir", r.tmp, "err", err)
		}
	}
}

func (r *runState) fail(msg string) (outcome, error) {
	r.sink.Write("Build failed: " + msg)
	return outcome{status: contracts.BuildFailed, mode: r.mode, msg: msg}, nil
}

// execute runs the steps. It returns a handled outcome, or an error for an
// infrastructure fault.
func (r *runState) execute(ctx context.Context) (outcome, error) {
	cfg := r.h.d.Config
	row := r.row
	gh := r.h.d.GitHub
	r.sink.AddSecret(cfg.RegistryPassword.Value())

	if row.SuspendedAt != nil {
		return r.fail("The GitHub App installation is suspended")
	}
	r.sink.Writef("Starting build of %s (app %s/%s)", row.FullName, row.ProjectSlug, row.AppSlug)

	// 1. Installation token, one repo, contents:read + statuses:write.
	repoName := row.FullName
	if i := strings.LastIndexByte(repoName, '/'); i >= 0 {
		repoName = repoName[i+1:]
	}
	tok, err := gh.InstallationToken(ctx, row.InstallationID, repoName)
	if err != nil {
		if errors.Is(err, github.ErrNotFound) {
			return r.fail("modulo can no longer reach this repository (the GitHub App access was removed?)")
		}
		return outcome{}, fmt.Errorf("installation token: %w", err)
	}
	r.tok = tok
	r.sink.AddSecret(tok.Value())

	// Resolve the sha (manual build) and the commit message when missing.
	r.sha = row.CommitSha.String
	if !row.CommitSha.Valid || row.CommitMessage.String == "" {
		ref := row.ProductionBranch
		if row.CommitSha.Valid {
			ref = row.CommitSha.String
		}
		c, err := gh.HeadCommit(ctx, tok, row.FullName, ref)
		if err != nil {
			if errors.Is(err, github.ErrNotFound) {
				return r.fail(fmt.Sprintf("Branch %q or the commit was not found", row.ProductionBranch))
			}
			return outcome{}, fmt.Errorf("resolve commit: %w", err)
		}
		if err := r.h.d.Q.SetBuildSha(ctx, db.SetBuildShaParams{ID: r.buildID, CommitSha: pgtype.Text{String: c.SHA, Valid: true}, CommitMessage: c.Message}); err != nil {
			return outcome{}, fmt.Errorf("store commit sha: %w", err)
		}
		r.sha = c.SHA
	}
	r.sink.Writef("Commit %s", r.sha[:7])
	r.status(ctx, "pending", "Build started")

	// Work area: <WORK_DIR>/build-*/{src,plan}.
	tmp, err := os.MkdirTemp(cfg.WorkDir, "build-")
	if err != nil {
		return outcome{}, fmt.Errorf("make work dir: %w", err)
	}
	r.tmp = tmp

	// 2. Clone.
	r.sink.Write("==> Cloning repository")
	src := filepath.Join(tmp, "src")
	err = r.h.h.Clone(ctx, CloneParams{
		URL: r.h.gitBase + "/" + row.FullName + ".git", Branch: row.ProductionBranch,
		SHA: r.sha, Dir: src, Token: tok.Value(),
	})
	r.tok.Zero() // the token's job is done (statuses re-mint below)
	switch {
	case err == nil:
	case errors.Is(err, ErrBranchMoved):
		return r.fail(fmt.Sprintf("Branch %s moved past this commit before it could be built", row.ProductionBranch))
	case errors.Is(err, ErrRepoAccess):
		return r.fail("GitHub refused access to the repository")
	default:
		return outcome{}, fmt.Errorf("clone: %w", err)
	}

	// 3. Mode.
	mode, contextDir, err := DetectMode(src, row.RootDir)
	switch {
	case err == nil:
	case errors.Is(err, ErrRootEscapes):
		return r.fail("The root directory points outside the repository")
	case errors.Is(err, ErrRootMissing):
		return r.fail(fmt.Sprintf("Root directory %q does not exist in the repository", row.RootDir))
	default:
		return outcome{}, fmt.Errorf("detect mode: %w", err)
	}
	r.mode = mode
	r.sink.Writef("Build mode: %s", mode)

	// 3b. modulo.yml: create and link the databases it declares.
	if msg, err := r.moduloYml(ctx, src); err != nil {
		return outcome{}, err
	} else if msg != "" {
		return r.fail(msg)
	}

	sp := SolveParams{
		Addr: r.h.d.BuildKitAddr, Mode: mode, ContextDir: contextDir,
		RegistryHost: cfg.RegistryPushHost, RegistryUser: cfg.RegistryUser,
		RegistryPass: cfg.RegistryPassword.Value(), Sink: r.sink,
	}
	if mode == contracts.BuildModeRailpack {
		r.sink.Write("==> Railpack: detecting how to build")
		plan := filepath.Join(tmp, "plan", PlanFile)
		if err := r.h.h.Prepare(ctx, cfg.RailpackBin, contextDir, plan, r.sink); err != nil {
			if ctx.Err() != nil {
				return outcome{}, ctx.Err()
			}
			var perr *os.PathError
			if errors.As(err, &perr) || errors.Is(err, os.ErrNotExist) {
				return outcome{}, fmt.Errorf("run railpack: %w", err)
			}
			return r.fail("Railpack could not work out how to build this project. Add a Dockerfile to take control")
		}
		sp.PlanDir = filepath.Dir(plan)
	} else if rel, _ := filepath.Rel(src, contextDir); rel != "." {
		r.sink.Writef("Using %s/Dockerfile", rel)
	}

	// 4. Build and push.
	sp.PushRef = fmt.Sprintf("%s/%s/%s:%s", cfg.RegistryPushHost, row.ProjectSlug, row.AppSlug, r.sha)
	if err := r.h.h.Solve(ctx, sp); err != nil {
		if ctx.Err() != nil {
			return outcome{}, ctx.Err()
		}
		if errors.Is(err, ErrBuildKitDown) || status.Code(err) == codes.Unavailable {
			return outcome{}, err
		}
		return r.fail(r.friendly(err))
	}
	// 5. The image's config must be small: huge labels would reach the
	// agent's memory through every Docker list and inspect.
	if chk := r.h.h.CheckImage; chk != nil {
		if err := chk(ctx, sp.PushRef); err != nil {
			if ctx.Err() != nil {
				return outcome{}, ctx.Err()
			}
			if imgcheck.IsRefusal(err) {
				return r.fail(err.Error())
			}
			return outcome{}, fmt.Errorf("check image size: %w", err)
		}
	}
	image := fmt.Sprintf("%s/%s/%s:%s", cfg.RegistryPullHost, row.ProjectSlug, row.AppSlug, r.sha)
	r.sink.Writef("Pushed %s", image)
	return outcome{status: contracts.BuildSucceeded, mode: mode, imageRef: image}, nil
}

// friendly turns a BuildKit error into one plain sentence for the build row.
func (r *runState) friendly(err error) string {
	s := err.Error()
	low := strings.ToLower(s)
	switch {
	case strings.Contains(low, "exit code: 137") || strings.Contains(low, "signal: killed") || strings.Contains(low, "out of memory"):
		return "The build ran out of memory"
	case strings.Contains(low, "dockerfile") && (strings.Contains(low, "no such file") || strings.Contains(low, "not found")):
		return "Dockerfile not found at ./Dockerfile"
	}
	s = firstLine(s)
	s = logsink.RedactTokens(s)
	for _, sec := range []string{r.h.d.Config.RegistryPassword.Value(), r.tok.Value()} {
		if len(sec) >= 4 {
			s = strings.ReplaceAll(s, sec, logsink.Replacement)
		}
	}
	if len([]rune(s)) > 300 {
		s = string([]rune(s)[:300]) + "…"
	}
	return s
}

// status posts a commit status. Failures are logged and never fail the build.
func (r *runState) status(ctx context.Context, state, desc string) {
	tok := r.tok
	if tok.Value() == "" {
		var err error
		repo := r.row.FullName[strings.LastIndexByte(r.row.FullName, '/')+1:]
		tok, err = r.h.d.GitHub.InstallationToken(ctx, r.row.InstallationID, repo)
		if err != nil {
			r.h.log.Warn("commit status skipped: no token", "build_id", r.buildID, "err", err)
			return
		}
		defer tok.Zero()
	}
	url := fmt.Sprintf("%s/projects/%s/apps/%s/builds/%s", r.h.d.Config.PanelBaseURL, r.row.ProjectSlug, r.row.AppSlug, r.buildID)
	if len(desc) > 140 {
		desc = desc[:140]
	}
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	err := r.h.d.GitHub.CreateStatus(sctx, tok, r.row.FullName, r.sha,
		github.Status{State: state, Context: github.StatusContext(r.row.AppSlug), TargetURL: url, Description: desc})
	if err != nil {
		r.h.log.Warn("commit status failed", "build_id", r.buildID, "state", state, "err", err)
	}
}

func (r *runState) finalStatus(ctx context.Context, out outcome) {
	if r.sha == "" {
		return
	}
	took := humanElapsed(time.Since(r.started))
	switch out.status {
	case contracts.BuildSucceeded:
		switch out.next {
		case deployQueued:
			// The deploy job posts the final state (through its notifier).
			r.status(ctx, "pending", "Build succeeded in "+took+", deploying")
		case appDeleting:
			// The app is going away: say nothing.
		default:
			r.status(ctx, "success", "Build succeeded in "+took)
		}
	case contracts.BuildTimedOut:
		r.status(ctx, "error", out.msg)
	case contracts.BuildCancelled:
		r.status(ctx, "error", stopMessage)
	default:
		r.status(ctx, "failure", "Build failed: "+out.msg)
	}
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// humanElapsed formats a duration as "2m 10s" or "45s".
func humanElapsed(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
}

// humanDuration formats a timeout as "15 minutes" or "90 seconds".
func humanDuration(d time.Duration) string {
	if d%time.Minute == 0 {
		n := int(d / time.Minute)
		if n == 1 {
			return "1 minute"
		}
		return fmt.Sprintf("%d minutes", n)
	}
	return fmt.Sprintf("%d seconds", int(d.Seconds()))
}

var _ io.Writer = (*logsink.LineWriter)(nil)
