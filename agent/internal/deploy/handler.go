package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/hostname"
	"github.com/ashis05/modulo/agent/internal/imgcheck"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// ReloadWait is how long the cutover waits for Traefik to pick up the new route.
const ReloadWait = 2 * time.Second

// Ports are the outside pieces a deploy needs. Docker and Router are required;
// the rest have defaults.
type Ports struct {
	Docker   dockerx.Docker
	Router   Router
	Notifier Notifier      // default NopNotifier (ghnotify supplies GitHub)
	Env      EnvLoader     // default NopEnv (the sealed-box loader replaces it)
	Store    logsink.Store // default LogStore on the pool
	Clock    Clock         // default real time
	// Images refuses an image whose config is too large, before it is pulled
	// (default: the registry check; tests may replace it).
	Images ImageChecker
	// StatePoll is how often the app container is checked while the probe runs (default 1 s).
	StatePoll time.Duration
	// PreRelease, if set, runs before a release command (snapshots). An
	// error stops the release and fails the deploy. Nil does nothing.
	PreRelease PreReleaseFunc
}

// ImageChecker is imgcheck.Checker's method, so tests can replace it.
type ImageChecker interface {
	// Check returns the manifest digest when every config the image can lead to is small.
	Check(ctx context.Context, ref string) (digest string, err error)
	// Digest returns the manifest digest the tag points to now.
	Digest(ctx context.Context, ref string) (string, error)
}

// Runtime runs deploy and reconcile jobs.
type Runtime struct {
	d     deps.Deps
	p     Ports
	slots chan struct{} // MAX_DEPLOYS
	log   *slog.Logger
	// afterCommit, set only by tests, runs after COMMIT returned: it can turn a
	// commit that did happen into one whose result is lost.
	afterCommit func() error
	// rereadFor and rereadPause bound how long a lost COMMIT result is looked
	// up again (defaults 30 s and 500 ms; tests shorten them).
	rereadFor, rereadPause time.Duration
}

// Env is the env loader the deploys use, so the rollback command sees
// exactly the env a deploy does.
func (rt *Runtime) Env() EnvLoader { return rt.p.Env }

// NewRuntime fills in the defaults.
func NewRuntime(d deps.Deps, p Ports) *Runtime {
	if p.Notifier == nil {
		p.Notifier = NopNotifier{}
	}
	if p.Env == nil {
		p.Env = NopEnv{}
	}
	if p.Store == nil {
		p.Store = LogStore{Pool: d.Pool}
	}
	if p.Images == nil {
		p.Images = imgcheck.ForConfig(d.Config)
	}
	if p.Clock == nil {
		p.Clock = realClock{}
	}
	if p.StatePoll <= 0 {
		p.StatePoll = time.Second
	}
	n := d.Config.MaxDeploys
	if n < 1 {
		n = 2
	}
	return &Runtime{d: d, p: p, slots: make(chan struct{}, n), log: d.Log}
}

// errDeployTimeout is the cause of the context deadline that bounds one deploy.
var errDeployTimeout = errors.New("deploy timed out")

var errNoDocker = errors.New("the agent has no Docker client configured")

// deployFailure is a handled result: the deployment failed, the job did not.
type deployFailure struct{ msg string }

func (f *deployFailure) Error() string { return f.msg }

func failf(format string, a ...any) error { return &deployFailure{msg: fmt.Sprintf(format, a...)} }

// Deploy is the handler for the "deploy" job type.
func (rt *Runtime) Deploy(ctx context.Context, job db.Job) error {
	if rt.p.Docker == nil {
		return queue.Permanent(errNoDocker)
	}
	var p contracts.DeployPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(fmt.Errorf("bad deploy payload: %w", err))
	}
	id, err := uuid.Parse(p.DeploymentID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("bad deployment id in payload: %w", err))
	}
	q := rt.d.Q
	first, err := q.GetDeploymentWithApp(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		rt.log.Warn("deploy job for a deployment that no longer exists", "deployment_id", id)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load deployment: %w", err)
	}
	if !active(first.Status) {
		return nil // finished or cancelled while queued, or done by an earlier attempt
	}

	// A hung pull, probe or Docker call must not hold the registry gate shared
	// for ever: registry GC waits on it, and new builds queue behind GC. A
	// release command has its own timeout and gets that much extra time here.
	if t := rt.d.Config.DeployTimeout; t > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, t+releaseBudget(first), errDeployTimeout)
		defer cancel()
	}

	// Pulls need the registry: registry GC waits for this deploy (and holds back new ones).
	defer rt.d.Gate.Shared()()

	// Deploys have their own slots, separate from the build slot.
	select {
	case rt.slots <- struct{}{}:
		defer func() { <-rt.slots }()
	case <-ctx.Done():
		return ctx.Err()
	}

	// One deploy per app at a time. The lock lives on the lock connection of
	// keylock, not on a pool connection; the context ends if it is lost.
	ctx, unlockApp, err := keylock.Lock(ctx, rt.d.Pool, "deploy:"+first.AppID.String())
	if err != nil {
		return fmt.Errorf("lock app for deploy: %w", err)
	}
	defer unlockApp()

	// What was true before the wait may not be now: reload.
	d, err := q.GetDeploymentWithApp(ctx, id)
	if err != nil {
		return fmt.Errorf("reload deployment: %w", err)
	}
	if !active(d.Status) {
		return nil
	}
	if d.AppStatus == string(contracts.AppDeleting) {
		return rt.cancel(ctx, d, "The app is being deleted")
	}
	newer, err := q.NewerQueuedDeploymentExists(ctx, d.DeploymentID)
	if err != nil {
		return fmt.Errorf("check newer deployments: %w", err)
	}
	if newer {
		return rt.cancel(ctx, d, "A newer deployment replaced this one before it started")
	}

	// Clean slate: a retried job starts the deployment again, log included.
	if err := q.ResetDeploymentToQueued(ctx, d.DeploymentID); err != nil {
		return fmt.Errorf("reset deployment: %w", err)
	}
	if err := q.DeleteDeploymentLogLines(ctx, d.DeploymentID); err != nil {
		return fmt.Errorf("clear old deploy log: %w", err)
	}
	n, err := q.StartDeployment(ctx, d.DeploymentID)
	if err != nil {
		return fmt.Errorf("start deployment: %w", err)
	}
	if n == 0 {
		return nil
	}

	sink := logsink.New(rt.p.Store, d.DeploymentID, logsink.Options{Log: rt.log})
	defer func() { _ = sink.Close() }()
	sink.AddSecret(rt.d.Config.RegistryPassword.Value())
	r := &run{rt: rt, d: d, sink: sink, url: "https://" + hostname.AppHost(rt.d.Config.AppHostTemplate, d.AppSlug, rt.d.Config.AppDomain)}
	return r.finish(ctx, r.execute(ctx))
}

func active(status string) bool {
	return status == string(contracts.DeploymentQueued) || status == string(contracts.DeploymentDeploying)
}

// cancel ends a deployment that never started.
func (rt *Runtime) cancel(ctx context.Context, d Deployment, why string) error {
	if err := rt.d.Q.CancelDeploymentIfActive(ctx, db.CancelDeploymentIfActiveParams{
		ID: d.DeploymentID, Error: pgtype.Text{String: why, Valid: true},
	}); err != nil {
		return fmt.Errorf("cancel deployment: %w", err)
	}
	_ = rt.d.Q.InsertDeploymentLogLine(ctx, db.InsertDeploymentLogLineParams{DeploymentID: d.DeploymentID, Line: "Cancelled: " + why})
	_ = rt.p.Store.Notify(ctx, d.DeploymentID)
	rt.log.Info("deployment cancelled", "deployment_id", d.DeploymentID, "why", why)
	return nil
}

// run is one deployment attempt.
type run struct {
	rt   *Runtime
	d    Deployment
	sink *logsink.Sink
	url  string

	container  string // the new container's name, once created
	prevName   string // the container that served before the cutover ("" if none)
	routeMoved bool   // the route file now points at the new container
	committed  bool   // the database says this deployment is live
	// commitUnknown: COMMIT returned an error and the status could not be
	// re-read, so nobody knows whether the cutover happened. Nothing is undone.
	commitUnknown bool
	superseded    []db.SupersedeLiveDeploymentsRow
}

// bg is a short context that survives cancellation, for cleanup and notices.
func (r *run) bg(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// notify calls the Notifier and only logs a failure (GitHub must not break a deploy).
func (r *run) notify(ctx context.Context, name string, f func(context.Context) error) {
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	if err := f(bg); err != nil {
		r.rt.log.Warn("deployment notification failed", "notify", name, "deployment_id", r.d.DeploymentID, "err", err)
	}
}

// finish turns execute's result into a job result and cleans up after failures.
func (r *run) finish(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var df *deployFailure
	switch {
	case errors.As(err, &df):
		r.abandon(ctx)
		return r.markFailed(ctx, df.msg)
	case errors.Is(context.Cause(ctx), errDeployTimeout):
		// Our own bound, not a shutdown: fail the deployment so it does not retry for ever.
		r.abandon(ctx)
		return r.markFailed(ctx, fmt.Sprintf("The deployment took longer than %s and was stopped.", r.rt.d.Config.DeployTimeout.Round(time.Second)))
	case ctx.Err() != nil:
		// Shutdown or a lost heartbeat: undo anything half done and let the
		// queue retry the job from a clean slate.
		r.abandon(ctx)
		_ = r.sink.Close()
		return ctx.Err()
	default:
		r.sink.Write("Deployment interrupted by an internal error; it will be retried")
		r.abandon(ctx)
		_ = r.sink.Close()
		return err
	}
}

// abandon undoes a deployment that did not go live: it puts the old route
// back if the cutover had happened, and removes the new container. The old
// container was never touched, so the old version keeps serving.
func (r *run) abandon(ctx context.Context) {
	if r.committed {
		return
	}
	if r.commitUnknown {
		// The server may have committed. Removing the new container would take
		// down a version the rows call live; restoring the old route would point
		// at a superseded one. Both containers and the route stay as they are, and
		// reconcile settles it from what the database says.
		r.rt.log.Warn("the cutover commit has an unknown result; leaving both containers for reconcile", "app", r.d.AppSlug, "deployment_id", r.d.DeploymentID)
		return
	}
	bg, cancel := r.bg(ctx)
	defer cancel()
	if r.routeMoved {
		var err error
		if r.prevName != "" {
			err = r.rt.p.Router.Write(bg, r.d.AppSlug, r.prevName, int(r.d.Port))
		} else {
			err = r.rt.p.Router.Remove(bg, r.d.AppSlug)
		}
		if err != nil {
			r.rt.log.Error("restoring the previous route failed", "app", r.d.AppSlug, "err", err)
		}
		r.routeMoved = false
	}
	if r.container != "" {
		if err := r.rt.p.Docker.Remove(bg, r.container); err != nil {
			r.rt.log.Warn("removing the new container failed", "container", r.container, "err", err)
		}
	}
}

// markFailed records a handled failure. The job itself succeeds.
func (r *run) markFailed(ctx context.Context, msg string) error {
	bg, cancel := r.bg(ctx)
	defer cancel()
	msg = r.sink.Clean(msg) // redact env values and tokens before they are stored or sent
	r.sink.Write("Deployment failed: " + msg)
	if prev := r.d.CurrentDeploymentID; prev.Valid {
		r.sink.Write("The previous version is still serving.")
	}
	if err := r.sink.Close(); err != nil {
		r.rt.log.Warn("writing the deploy log failed", "err", err)
	}
	if err := r.rt.d.Q.MarkDeploymentFailed(bg, db.MarkDeploymentFailedParams{
		ID: r.d.DeploymentID, Error: pgtype.Text{String: msg, Valid: true},
	}); err != nil {
		return fmt.Errorf("mark deployment failed: %w", err)
	}
	_ = r.rt.p.Store.Notify(bg, r.d.DeploymentID)
	r.notify(ctx, "Failed", func(c context.Context) error { return r.rt.p.Notifier.Failed(c, r.d, r.url, msg) })
	r.rt.log.Info("deployment failed", "deployment_id", r.d.DeploymentID, "app", r.d.AppSlug, "reason", msg)
	return nil
}

// execute runs the steps. It returns nil when the deployment went live, a
// *deployFailure for a handled failure, or an error for an infrastructure fault.
func (r *run) execute(ctx context.Context) error {
	rt, d, sink := r.rt, r.d, r.sink
	cfg := rt.d.Config
	r.container = ContainerName(d.AppSlug, d.DeploymentID)

	if err := r.restoreOwnRoute(ctx); err != nil {
		return err
	}
	sink.Writef("==> Deploying %s (image %s)", d.AppSlug, d.ImageRef)
	r.notify(ctx, "Deploying", func(c context.Context) error { return rt.p.Notifier.Deploying(c, d, r.url) })

	// 3. Network, with Traefik connected.
	idx, err := AssignSubnet(ctx, rt.d.Pool, d.ProjectID)
	if errors.Is(err, ErrNoSubnet) {
		return failf("There is no free network address left for this project")
	}
	if err != nil {
		return err
	}
	netName, _, err := EnsureProjectNetwork(ctx, rt.p.Docker, cfg.TraefikContainer, d.ProjectID, idx)
	if err != nil {
		return err
	}
	sink.Writef("Network %s is ready", netName)

	// 4. Check the image's config size, then pull. This is the one place every
	// user-built image passes before it runs: a new build, a redeploy and a
	// rollback are all deploy jobs.
	sink.Write("==> Checking the image")
	checked, err := rt.p.Images.Check(ctx, d.ImageRef)
	if err != nil {
		switch {
		case errors.Is(err, imgcheck.ErrNotInRegistry):
			return failf("The image is no longer in the registry. Build this commit again.")
		case imgcheck.IsRefusal(err):
			return failf("%s", err.Error())
		}
		return fmt.Errorf("check image size: %w", err)
	}
	sink.Write("==> Pulling the image")
	if err := rt.p.Docker.PullImage(ctx, d.ImageRef, dockerx.PullAuth{User: cfg.RegistryUser, Password: cfg.RegistryPassword}); err != nil {
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "not found") || strings.Contains(low, "manifest unknown") || strings.Contains(low, "no such") {
			return failf("The image is no longer in the registry. Build this commit again.")
		}
		return err
	}
	// The tag must still be the image that was checked: it could have been
	// replaced between the check and the pull. If not, nothing is created; the
	// job fails with an ordinary error and is retried (and checked again).
	if now, err := rt.p.Images.Digest(ctx, d.ImageRef); err != nil {
		return fmt.Errorf("re-check image digest: %w", err)
	} else if now != checked {
		return errors.New("the image tag changed while it was being pulled; the deployment will be retried")
	}

	// 5. Env and the container.
	var (
		env          map[string]string
		extraSecrets []string
		envNotes     []string
	)
	if ol, ok := rt.p.Env.(EnvOverlayLoader); ok {
		env, extraSecrets, envNotes, err = ol.LoadEnvOverlay(ctx, d.AppID)
	} else {
		env, err = rt.p.Env.LoadEnv(ctx, d.AppID)
	}
	var ev *EnvValueError
	var dnr *DatabaseNotReadyError
	var cnr *CrateNotReadyError
	switch {
	case errors.As(err, &ev):
		return failf("%s", ev.Error())
	case errors.As(err, &dnr):
		return failf("%s", dnr.Error())
	case errors.As(err, &cnr):
		return failf("%s", cnr.Error())
	case err != nil:
		return fmt.Errorf("load env: %w", err)
	}
	// Register every value (URLs and database passwords) before any line that
	// could contain one is written.
	for _, v := range env {
		sink.AddSecret(v)
	}
	for _, v := range extraSecrets {
		sink.AddSecret(v)
	}
	for _, n := range envNotes {
		sink.Write(n)
	}
	imageUser, err := rt.p.Docker.InspectImageUser(ctx, d.ImageRef)
	if err != nil {
		return err
	}
	// Always read the image's passwd and group (not only for a user name): even
	// the fallback uid is checked against the names the image defines.
	passwd, group, err := rt.p.Docker.ImageAccounts(ctx, d.ImageRef)
	if err != nil {
		return err
	}
	user, err := ResolveAppUser(imageUser, passwd, group)
	if err != nil {
		return failf("%s", err.Error())
	}
	spec := BuildSpec(d, env, user)
	if p := dockerx.HardeningProblems(spec, !d.ReadOnlyRootfs); len(p) > 0 {
		return failf("Internal error: the container settings were not hardened (%s)", strings.Join(p, "; "))
	}
	// The release command (migrations), before the new version starts.
	if err := r.release(ctx, env, user); err != nil {
		return err
	}
	// A retry (or a crash) may have left a container of this name.
	if err := rt.p.Docker.Remove(ctx, spec.Name); err != nil {
		return err
	}
	sink.Writef("==> Starting %s as user %s", spec.Name, spec.User)
	id, err := rt.p.Docker.CreateAndStart(ctx, spec)
	if err != nil {
		return err
	}
	if err := rt.d.Q.SetDeploymentContainer(ctx, db.SetDeploymentContainerParams{
		ID: d.DeploymentID, ContainerName: pgtype.Text{String: spec.Name, Valid: true}, ContainerID: pgtype.Text{String: id, Valid: true},
	}); err != nil {
		return fmt.Errorf("record container: %w", err)
	}

	// 6. Health check.
	if err := r.healthCheck(ctx, spec.Name); err != nil {
		return err
	}

	// 7. Cutover: the single step that changes what users see.
	if d.CurrentDeploymentID.Valid {
		if prev, err := rt.d.Q.GetDeploymentWithApp(ctx, d.CurrentDeploymentID.UUID); err == nil {
			r.prevName = prev.ContainerName.String
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("load current deployment: %w", err)
		}
	}
	sink.Write("==> Switching traffic to the new version")
	r.routeMoved = true // set first: a write that fails half way is undone too
	if err := rt.p.Router.Write(ctx, d.AppSlug, spec.Name, int(d.Port)); err != nil {
		return fmt.Errorf("write route: %w", err)
	}
	if err := rt.p.Clock.Sleep(ctx, ReloadWait); err != nil {
		return err
	}

	// 8. One transaction: old live -> superseded first, then the new one live.
	if err := r.commit(ctx); err != nil {
		return err
	}
	sink.Writef("Live at %s", r.url)
	r.notify(ctx, "Live", func(c context.Context) error { return rt.p.Notifier.Live(c, d, r.url) })
	for _, old := range r.superseded {
		if od, err := rt.d.Q.GetDeploymentWithApp(ctx, old.ID); err == nil {
			r.notify(ctx, "Superseded", func(c context.Context) error { return rt.p.Notifier.Superseded(c, od, r.url) })
		}
	}

	// 9. Retire the old container after the grace period.
	r.retireOld(ctx)
	return nil
}

func (r *run) commit(ctx context.Context) error {
	rt := r.rt
	tx, err := rt.d.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin cutover: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := rt.d.Q.WithTx(tx)
	old, err := q.SupersedeLiveDeployments(ctx, db.SupersedeLiveDeploymentsParams{AppID: r.d.AppID, KeepID: r.d.DeploymentID})
	if err != nil {
		return fmt.Errorf("supersede old deployment: %w", err)
	}
	if err := q.MarkDeploymentLive(ctx, r.d.DeploymentID); err != nil {
		return fmt.Errorf("mark deployment live: %w", err)
	}
	if err := q.SetAppCurrentDeployment(ctx, db.SetAppCurrentDeploymentParams{AppID: r.d.AppID, DeploymentID: uuid.NullUUID{UUID: r.d.DeploymentID, Valid: true}}); err != nil {
		return fmt.Errorf("set current deployment: %w", err)
	}
	err = tx.Commit(ctx)
	if err == nil && rt.afterCommit != nil {
		err = rt.afterCommit()
	}
	if err != nil {
		// The connection or the context ended around COMMIT: the server may have
		// committed. Read the status back on a fresh context before anything is undone.
		bg, cancel := r.bg(ctx)
		defer cancel()
		cur, rerr := r.rereadStatus(bg)
		switch {
		case rerr != nil:
			r.commitUnknown = true
			return fmt.Errorf("commit cutover (result unknown): %w", err)
		case cur.Status == string(contracts.DeploymentLive):
			r.committed = true
			r.superseded = old
			return nil
		default:
			return fmt.Errorf("commit cutover: %w", err)
		}
	}
	r.committed = true
	r.superseded = old
	return nil
}

// rereadStatus reads the deployment back after a COMMIT whose result was lost.
// A database that is only briefly out of reach is waited for (30 s by default).
func (r *run) rereadStatus(ctx context.Context) (Deployment, error) {
	rt := r.rt
	forD, pause := rt.rereadFor, rt.rereadPause
	if forD <= 0 {
		forD = 30 * time.Second
	}
	if pause <= 0 {
		pause = 500 * time.Millisecond
	}
	deadline := time.Now().Add(forD)
	for {
		cur, err := rt.d.Q.GetDeploymentWithApp(ctx, r.d.DeploymentID)
		if err == nil || time.Now().Add(pause).After(deadline) {
			return cur, err
		}
		select {
		case <-time.After(pause):
		case <-ctx.Done():
			return cur, err
		}
	}
}

// restoreOwnRoute handles a retry after a cutover whose commit turned out to
// have rolled back: the route may still target this deployment's own container
// while the old version, still live in the rows, runs. The route goes back to
// it before this attempt removes the container. Called under the app lock.
func (r *run) restoreOwnRoute(ctx context.Context) error {
	rt, d := r.rt, r.d
	if !d.CurrentDeploymentID.Valid {
		return nil
	}
	rs, err := rt.p.Router.List(ctx)
	if err != nil {
		return fmt.Errorf("list routes: %w", err)
	}
	own := false
	for _, x := range rs {
		if x.AppSlug == d.AppSlug && x.ContainerName == r.container {
			own = true
		}
	}
	if !own {
		return nil
	}
	prev, err := rt.d.Q.GetDeploymentWithApp(ctx, d.CurrentDeploymentID.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load current deployment: %w", err)
	}
	if prev.Status != string(contracts.DeploymentLive) || prev.ContainerName.String == "" {
		return nil
	}
	st, err := rt.p.Docker.InspectState(ctx, prev.ContainerName.String)
	if err != nil {
		return err
	}
	if !st.Exists || !st.Running {
		return nil
	}
	if err := rt.p.Router.Write(ctx, d.AppSlug, prev.ContainerName.String, int(d.Port)); err != nil {
		return fmt.Errorf("restore route: %w", err)
	}
	r.sink.Write("The route still pointed at this deployment's container from an earlier attempt; the running version has it back")
	return nil
}

// retireOld waits the grace period (requests in flight, Traefik reload), then
// stops and removes the old containers. If the agent is shutting down, the
// old container is left for reconcile to remove: the new version is live.
func (r *run) retireOld(ctx context.Context) {
	var names []string
	for _, o := range r.superseded {
		if o.ContainerName.Valid && o.ContainerName.String != "" && o.ContainerName.String != r.container {
			names = append(names, o.ContainerName.String)
		}
	}
	if len(names) == 0 {
		return
	}
	grace := r.rt.d.Config.DeployGrace
	r.sink.Writef("Stopping the old version in %s", grace.Round(time.Second))
	_ = r.sink.Close() // the log is complete once the new version is live
	_ = r.rt.p.Store.Notify(context.WithoutCancel(ctx), r.d.DeploymentID)
	if err := r.rt.p.Clock.Sleep(ctx, grace); err != nil {
		r.rt.log.Info("shutdown during the grace period; reconcile will remove the old container", "containers", names)
		return
	}
	for _, n := range names {
		if err := r.rt.p.Docker.Stop(ctx, n, 10*time.Second); err != nil {
			r.rt.log.Warn("stopping the old container failed", "container", n, "err", err)
			continue
		}
		if err := r.rt.p.Docker.Remove(ctx, n); err != nil {
			r.rt.log.Warn("removing the old container failed", "container", n, "err", err)
		}
	}
}
