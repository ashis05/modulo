package deploy

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// The release command. It runs once per deploy, in a hardened
// twin of the app container (BuildReleaseSpec), after the image is pulled and
// the env is loaded and before the new app container is created. A release that
// does not succeed fails the deploy: the old version keeps serving and no route
// is written.

// PreReleaseInput is what a pre-release hook (snapshots) is given.
type PreReleaseInput struct {
	// D is the deployment being released.
	D Deployment
	// RunID is the release_runs row of this release (status running).
	RunID uuid.UUID
	// Log writes one line to the deployment log, through the sink's redaction.
	Log func(format string, a ...any)
}

// PreReleaseFunc runs after the release_runs row exists and before the command
// starts (Ports.PreRelease). A returned error stops the release: the command is
// not run, the run is closed as failed with ReleaseErrSnapshotFailed and the
// deploy fails; the old version keeps serving. A hook that only warns (a
// database too large for a snapshot) returns nil. It is called only when the
// release command will run: never for a rollback deploy or an app with no
// release command.
type PreReleaseFunc func(ctx context.Context, in PreReleaseInput) error

// releaseSkipFor reports whether the release step does nothing for d, and why
// (empty when there is simply no command).
func releaseSkipFor(d Deployment) (skip bool, rollback bool) {
	if !d.ReleaseCommand.Valid || strings.TrimSpace(d.ReleaseCommand.String) == "" {
		return true, false
	}
	if d.Trigger == string(contracts.DeployTriggerRollback) {
		return true, true
	}
	return false, false
}

// releaseTimeout is the app's release timeout in seconds, or the default.
func releaseTimeout(d Deployment) time.Duration {
	s := int(d.ReleaseTimeoutSeconds)
	if s < contracts.ReleaseTimeoutMin || s > contracts.ReleaseTimeoutMax {
		s = contracts.ReleaseTimeoutDefault
	}
	return time.Duration(s) * time.Second
}

// releaseBudget is the extra time the deploy bound gets when a release command
// will run, so a 15-minute migration does not hit the 10-minute deploy bound.
func releaseBudget(d Deployment) time.Duration {
	if skip, _ := releaseSkipFor(d); skip {
		return 0
	}
	return releaseTimeout(d)
}

var commitShaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// release runs the release command, if the app has one. It returns nil when
// there was nothing to do or the command succeeded, a *deployFailure for a
// handled failure, and ctx's error when the job was cancelled (the queue then
// retries the deploy, which runs the release again: a release command must be
// safe to run twice).
func (r *run) release(ctx context.Context, env map[string]string, user string) error {
	rt, d, sink := r.rt, r.d, r.sink
	skip, rollback := releaseSkipFor(d)
	if skip {
		if rollback {
			sink.Write("==> Skipping the release command (this deployment is a rollback)")
		}
		return nil
	}
	command := d.ReleaseCommand.String
	timeout := releaseTimeout(d)

	spec := BuildReleaseSpec(d, env, user, command)
	if p := dockerx.HardeningProblems(spec, !d.ReadOnlyRootfs); len(p) > 0 {
		return failf("Internal error: the release container settings were not hardened (%s)", strings.Join(p, "; "))
	}

	from := sink.Lines()
	params := db.InsertReleaseRunRunningParams{
		AppID: d.AppID, ProjectID: d.ProjectID,
		DeploymentID: uuid.NullUUID{UUID: d.DeploymentID, Valid: true},
		Command:      pgtype.Text{String: command, Valid: true},
		RequestedBy:  d.RequestedBy,
		LogFromSeq:   pgtype.Int4{Int32: int32(from), Valid: true},
	}
	if d.CommitSha.Valid && commitShaRe.MatchString(d.CommitSha.String) {
		params.CommitSha = d.CommitSha
	}
	runID, err := rt.d.Q.InsertReleaseRunRunning(ctx, params)
	if err != nil {
		return fmt.Errorf("record release run: %w", err)
	}

	// finish closes the row with a context that survives cancellation.
	finish := func(status contracts.ReleaseRunStatus, exit *int, code string) {
		bg, cancel := r.bg(ctx)
		defer cancel()
		to := sink.Lines() - 1
		if to < from {
			to = from
		}
		fp := db.FinishReleaseRunParams{
			ID: runID, Status: string(status),
			LogToSeq: pgtype.Int4{Int32: int32(to), Valid: true},
		}
		if exit != nil {
			fp.ExitCode = pgtype.Int4{Int32: int32(*exit), Valid: true}
		}
		if code != "" {
			fp.ErrorCode = pgtype.Text{String: code, Valid: true}
		}
		if _, err := rt.d.Q.FinishReleaseRun(bg, fp); err != nil {
			rt.log.Warn("closing the release run failed", "deployment_id", d.DeploymentID, "err", err)
		}
	}

	sink.Writef("==> Running the release command (timeout %ds)", int(timeout/time.Second))
	sink.Write("$ " + command) // the user's own text; the sink redacts env values in it

	// Snapshots of the app's linked databases are taken here. An
	// error means the release must not run.
	if err := r.beforeRelease(ctx, runID); err != nil {
		if ctx.Err() != nil {
			finish(contracts.ReleaseCancelled, nil, contracts.ReleaseErrCancelled)
			return ctx.Err()
		}
		finish(contracts.ReleaseFailed, nil, contracts.ReleaseErrSnapshotFailed)
		return failf("The snapshot before the release could not be taken, so the release command was not run")
	}

	// A retry (or a crash) may have left a container of this name.
	if err := rt.p.Docker.Remove(ctx, spec.Name); err != nil {
		finish(contracts.ReleaseFailed, nil, contracts.ReleaseErrInternal)
		return err
	}

	// One writer per stream, so a half line on stdout is never joined to one on
	// stderr. Both go through the sink, which redacts whole lines.
	wOut, wErr := newReleaseWriter(sink), newReleaseWriter(sink)
	started := time.Now()
	code, runErr := rt.p.Docker.RunOneShotStreamBoth(ctx, spec, nil, wOut, wErr, timeout)
	_ = wOut.Close()
	_ = wErr.Close()
	took := time.Now().Sub(started).Round(time.Second)

	switch {
	case runErr == nil && code == 0:
		sink.Writef("==> The release command finished (exit 0, %s)", took)
		zero := 0
		finish(contracts.ReleaseSucceeded, &zero, "")
		return nil
	case runErr == nil:
		sink.Writef("==> The release command failed (exit %d, %s)", code, took)
		finish(contracts.ReleaseFailed, &code, contracts.ReleaseErrCommandFailed)
		return failf("The release command failed with exit code %d", code)
	case ctx.Err() != nil:
		sink.Write("==> The release command was interrupted")
		finish(contracts.ReleaseCancelled, nil, contracts.ReleaseErrCancelled)
		return ctx.Err()
	case errors.Is(runErr, dockerx.ErrOneShotDeadline):
		sink.Writef("==> The release command did not finish within %ds and was stopped", int(timeout/time.Second))
		finish(contracts.ReleaseTimedOut, nil, contracts.ReleaseErrTimedOut)
		return failf("The release command did not finish within %d seconds and was stopped", int(timeout/time.Second))
	case errors.Is(runErr, dockerx.ErrOneShotNotStarted):
		sink.Write("==> The release command could not be started; the image may have no /bin/sh")
		finish(contracts.ReleaseFailed, nil, contracts.ReleaseErrNotStarted)
		return failf("The release command could not be started; the image may have no /bin/sh")
	default:
		// Docker or the agent failed: not the command's fault. The deploy is retried.
		finish(contracts.ReleaseFailed, nil, contracts.ReleaseErrInternal)
		return fmt.Errorf("run release command: %w", runErr)
	}
}

// beforeRelease takes a snapshot of every linked Postgres database of the app,
// before the command runs. It calls Ports.PreRelease when one is set (the snapshot
// package supplies it), and does nothing otherwise. A failed snapshot blocks the
// release; a database over the size cap is only a warning and returns nil.
func (r *run) beforeRelease(ctx context.Context, runID uuid.UUID) error {
	if r.rt.p.PreRelease == nil {
		return nil
	}
	return r.rt.p.PreRelease(ctx, PreReleaseInput{D: r.d, RunID: runID, Log: r.sink.Writef})
}

// RecoverReleaseRuns runs once at agent start, before the worker takes jobs:
// nothing is running yet, so a release run still marked running belongs to a
// dead process. It is closed as failed with the code "interrupted". The deploy
// it belonged to is retried by the queue, which runs the release again. The
// release container itself is removed by the startup sweep of one-shots.
func RecoverReleaseRuns(ctx context.Context, d deps.Deps) {
	if d.Q == nil {
		return
	}
	if _, err := d.Q.FailRunningReleaseRuns(ctx); err != nil && ctx.Err() == nil {
		d.Log.Warn("release run recovery failed")
	}
}
