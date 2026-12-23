package releasectl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// rollbackName is the container of one rollback command run.
func rollbackName(slug string, runID uuid.UUID) string {
	return runtimenames.Get().AppPrefix + "rollback-" + slug + "-" + deploy.ShortID(runID)
}

func rollbackTimeout(seconds int32) time.Duration {
	s := int(seconds)
	if s < contracts.ReleaseTimeoutMin || s > contracts.ReleaseTimeoutMax {
		s = contracts.ReleaseTimeoutDefault
	}
	return time.Duration(s) * time.Second
}

// Rollback is the release_rollback job: "Undo last migration". It runs the app's
// rollback command in a release twin of the LIVE deployment's image (that image
// has the migration files that are applied), with the app's env, hardening and
// release timeout. The app is not stopped or restarted: it keeps serving.
func (s *Service) Rollback(ctx context.Context, job db.Job) error {
	a, err := s.begin(ctx, job, contracts.ReleaseKindRollback)
	if a == nil {
		return err
	}
	status, exit, code := a.safeRollback(ctx)
	a.finish(ctx, status, exit, code)
	return nil
}

// safeRollback runs the rollback and turns a panic into a failed run, so the row
// is never left running (the deferred unlocks inside rollback still run).
func (a *action) safeRollback(ctx context.Context) (status contracts.ReleaseRunStatus, exit *int, code string) {
	defer func() {
		if r := recover(); r != nil {
			a.s.log.Error("rollback panicked", "run_id", a.run.ID)
			status, exit, code = contracts.ReleaseFailed, nil, contracts.ReleaseErrInternal
		}
	}()
	return a.rollback(ctx)
}

func (a *action) rollback(ctx context.Context) (status contracts.ReleaseRunStatus, exit *int, code string) {
	s, sink := a.s, a.sink
	fail := func(code string, format string, args ...any) (contracts.ReleaseRunStatus, *int, string) {
		if format != "" {
			sink.Writef(format, args...)
		}
		return contracts.ReleaseFailed, nil, code
	}
	if ok, err := a.allowed(ctx); err != nil {
		s.log.Warn("rollback: role check failed", "run_id", a.run.ID, "err", err)
		return fail(contracts.ReleaseErrInternal, "The rollback could not check who asked for it")
	} else if !ok {
		return fail(contracts.ReleaseErrNotAllowed, "The person who asked for this no longer has permission to run it")
	}
	if a.app.Status != string(contracts.AppActive) {
		return fail(contracts.ReleaseErrNotFound, "The app is being deleted")
	}
	// The app's own rollback command: still set, and the one the admin saw.
	cmd := strings.TrimSpace(a.run.Command.String)
	if !a.app.RollbackCommand.Valid || strings.TrimSpace(a.app.RollbackCommand.String) == "" || cmd == "" {
		return fail(contracts.ReleaseErrNoCommand, "This app has no rollback command")
	}
	if strings.TrimSpace(a.app.RollbackCommand.String) != cmd {
		return fail(contracts.ReleaseErrCommandChanged, "The app's rollback command changed after this was requested, so nothing was run")
	}
	if !a.app.CurrentDeploymentID.Valid {
		return fail(contracts.ReleaseErrNotLive, "This app has no live deployment")
	}
	// Not during a deploy of the app, and no deploy starts until this ends.
	lctx, unlock, ok, err := a.lockApps(ctx, []uuid.UUID{a.app.ID})
	if err != nil {
		s.log.Warn("rollback: lock failed", "run_id", a.run.ID, "err", err)
		return fail(contracts.ReleaseErrInternal, "")
	}
	if !ok {
		return fail(contracts.ReleaseErrBusy, "A deploy of this app is running or queued. Try again when it has finished")
	}
	defer unlock()
	ctx = lctx

	// The app may have been redeployed while this waited for the lock.
	app, err := s.d.Q.GetAppRelease(ctx, a.app.ID)
	if err != nil || !app.CurrentDeploymentID.Valid {
		return fail(contracts.ReleaseErrNotLive, "This app has no live deployment")
	}
	// The command was copied into the run when it was created; run it only if it
	// is still the app's command now (an admin may have changed it since).
	if !app.RollbackCommand.Valid || strings.TrimSpace(app.RollbackCommand.String) != cmd {
		return fail(contracts.ReleaseErrCommandChanged, "The app's rollback command changed after this was requested, so nothing was run")
	}
	d, err := s.d.Q.GetDeploymentWithApp(ctx, app.CurrentDeploymentID.UUID)
	if err != nil || d.Status != string(contracts.DeploymentLive) || d.ImageRef == "" {
		return fail(contracts.ReleaseErrNotLive, "This app has no live deployment")
	}
	a.extra["deployment_id"] = d.DeploymentID.String()
	timeout := rollbackTimeout(d.ReleaseTimeoutSeconds)

	if s.d.Docker == nil || s.Env == nil {
		return fail(contracts.ReleaseErrInternal, "The agent is not set up to run this")
	}
	// Env exactly as a deploy loads it, every value registered before any line is written.
	var (
		env   map[string]string
		extra []string
		notes []string
	)
	if ol, ok := s.Env.(deploy.EnvOverlayLoader); ok {
		env, extra, notes, err = ol.LoadEnvOverlay(ctx, d.AppID)
	} else {
		env, err = s.Env.LoadEnv(ctx, d.AppID)
	}
	var ev *deploy.EnvValueError
	var dnr *deploy.DatabaseNotReadyError
	var cnr *deploy.CrateNotReadyError
	switch {
	case errors.As(err, &ev):
		return fail(contracts.ReleaseErrInternal, "%s", ev.Error())
	case errors.As(err, &dnr):
		return fail(contracts.ReleaseErrInternal, "%s", dnr.Error())
	case errors.As(err, &cnr):
		return fail(contracts.ReleaseErrInternal, "%s", cnr.Error())
	case err != nil:
		s.log.Warn("rollback: load env failed", "run_id", a.run.ID, "err", err)
		return fail(contracts.ReleaseErrInternal, "The app's variables could not be loaded")
	}
	for _, v := range env {
		sink.AddSecret(v)
	}
	for _, v := range extra {
		sink.AddSecret(v)
	}
	for _, n := range notes {
		sink.Write(n)
	}

	dk := s.d.Docker
	if ok, err := dk.ImageExists(ctx, d.ImageRef); err != nil {
		return fail(contracts.ReleaseErrInternal, "")
	} else if !ok {
		sink.Write("==> Pulling the live image")
		if err := dk.PullImage(ctx, d.ImageRef, dockerx.PullAuth{User: s.d.Config.RegistryUser, Password: s.d.Config.RegistryPassword}); err != nil {
			return fail(contracts.ReleaseErrNotLive, "The live image is no longer available")
		}
	}
	imageUser, err := dk.InspectImageUser(ctx, d.ImageRef)
	if err != nil {
		return fail(contracts.ReleaseErrInternal, "")
	}
	passwd, group, err := dk.ImageAccounts(ctx, d.ImageRef)
	if err != nil {
		return fail(contracts.ReleaseErrInternal, "")
	}
	user, err := deploy.ResolveAppUser(imageUser, passwd, group)
	if err != nil {
		return fail(contracts.ReleaseErrInternal, "%s", err.Error())
	}
	spec := deploy.BuildReleaseSpec(d, env, user, cmd)
	spec.Name = rollbackName(d.AppSlug, a.run.ID)
	if p := dockerx.HardeningProblems(spec, !d.ReadOnlyRootfs); len(p) > 0 || len(spec.Mounts) > 0 {
		return fail(contracts.ReleaseErrInternal, "Internal error: the rollback container settings were not hardened (%s)", strings.Join(p, "; "))
	}

	sink.Writef("==> Running the rollback command (timeout %ds)", int(timeout/time.Second))
	sink.Write("$ " + cmd) // the admin's own text; the sink redacts env values in it
	// A container of this name can only be left by an earlier attempt of this run.
	if err := dk.Remove(ctx, spec.Name); err != nil {
		return fail(contracts.ReleaseErrInternal, "")
	}
	wOut, wErr := deploy.NewLineWriter(sink), deploy.NewLineWriter(sink)
	started := time.Now()
	codeN, runErr := dk.RunOneShotStreamBoth(ctx, spec, nil, wOut, wErr, timeout)
	_ = wOut.Close()
	_ = wErr.Close()
	took := time.Since(started).Round(time.Second)

	switch {
	case runErr == nil && codeN == 0:
		sink.Writef("==> The rollback command finished (exit 0, %s)", took)
		zero := 0
		return contracts.ReleaseSucceeded, &zero, ""
	case runErr == nil:
		sink.Writef("==> The rollback command failed (exit %d, %s)", codeN, took)
		return contracts.ReleaseFailed, &codeN, contracts.ReleaseErrCommandFailed
	case ctx.Err() != nil:
		sink.Write("==> The rollback command was interrupted")
		return contracts.ReleaseCancelled, nil, contracts.ReleaseErrCancelled
	case errors.Is(runErr, dockerx.ErrOneShotDeadline):
		sink.Writef("==> The rollback command did not finish within %ds and was stopped", int(timeout/time.Second))
		return contracts.ReleaseTimedOut, nil, contracts.ReleaseErrTimedOut
	case errors.Is(runErr, dockerx.ErrOneShotNotStarted):
		sink.Write("==> The rollback command could not be started; the image may have no /bin/sh")
		return contracts.ReleaseFailed, nil, contracts.ReleaseErrNotStarted
	default:
		s.log.Warn("rollback: running the command failed", "run_id", a.run.ID, "err", fmt.Sprint(runErr))
		sink.Write("==> The rollback command could not be run")
		return contracts.ReleaseFailed, nil, contracts.ReleaseErrInternal
	}
}
