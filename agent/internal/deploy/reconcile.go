package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ReconcileEvery is how often a reconcile job is queued (and once at start).
const ReconcileEvery = time.Hour

// probeMaxAge is how long a probe may run before reconcile removes it. A
// probe lives at most the health timeout (300 s at most).
const probeMaxAge = 10 * time.Minute

// graceMargin is added to the deploy grace period before the follow-up
// reconcile at start, so a superseded container is past its grace by then.
const graceMargin = 5 * time.Second

// QueueReconcile queues a reconcile job unless one is already waiting. Every
// trigger (start, hourly, Traefik start) goes through here, so a reconcile
// always runs as a normal job under the worker's locks and gates.
func QueueReconcile(ctx context.Context, q *db.Queries, log *slog.Logger) {
	_, err := q.InsertJobIfNoneQueued(ctx, db.InsertJobIfNoneQueuedParams{Type: string(contracts.JobReconcile), Payload: []byte(`{}`)})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
		log.Error("schedule reconcile failed", "err", err)
	}
}

// ScheduleReconcile queues a reconcile job at start, once more just after the
// deploy grace period (an old container whose grace was still running when the
// agent restarted is removed then), and then hourly.
func ScheduleReconcile(ctx context.Context, q *db.Queries, log *slog.Logger, grace time.Duration) {
	queue := func() { QueueReconcile(ctx, q, log) }
	queue()
	followUp := time.NewTimer(grace + graceMargin)
	defer followUp.Stop()
	t := time.NewTicker(ReconcileEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-followUp.C:
			queue()
		case <-t.C:
			queue()
		}
	}
}

// StartWatcher is the part of Docker that WatchContainerStarts needs.
type StartWatcher interface {
	WatchStarts(ctx context.Context, name string) (<-chan struct{}, <-chan error)
}

// WatchOptions tunes WatchContainerStarts. Zero values take the defaults.
type WatchOptions struct {
	Debounce   time.Duration // events within this window of the first give one trigger (default 2 s)
	MinBackoff time.Duration // first wait before resubscribing (default 1 s)
	MaxBackoff time.Duration // longest wait (default 30 s)
}

// WatchContainerStarts calls trigger shortly after the named container starts.
// A recreated or restarted Traefik comes back without its project-network
// attachments, so the agent reconciles when it sees the start. Several starts
// inside Debounce give one trigger. If the stream fails or closes it
// resubscribes with backoff, and triggers once after each resubscribe because
// a start may have been missed in the gap. It returns only when ctx ends.
func WatchContainerStarts(ctx context.Context, w StartWatcher, name string, trigger func(), log *slog.Logger, o WatchOptions) {
	if o.Debounce <= 0 {
		o.Debounce = 2 * time.Second
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = time.Second
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 30 * time.Second
	}
	backoff := o.MinBackoff
	first := true
	for ctx.Err() == nil {
		starts, errs := w.WatchStarts(ctx, name)
		if !first {
			log.Info("docker event stream resubscribed", "container", name)
			trigger()
		}
		first = false
		healthy := false
		var timer <-chan time.Time
		var err error
	stream:
		for {
			select {
			case <-ctx.Done():
				return
			case <-starts:
				healthy = true
				if timer == nil {
					timer = time.After(o.Debounce)
				}
			case <-timer:
				timer = nil
				log.Info("container started, queueing a reconcile", "container", name)
				trigger()
			case err = <-errs:
				break stream
			}
		}
		if healthy {
			backoff = o.MinBackoff
		}
		log.Info("docker event stream ended, resubscribing", "container", name, "err", err, "wait", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, o.MaxBackoff)
	}
}

// Reconcile is the handler for the "reconcile" job type. Docker forgets a
// network connect when Traefik is recreated, and the agent can crash between
// steps; this makes Docker and the route files match the database again. It
// never starts anything: a live app whose container is gone is reported, and
// a deploy or Promote fixes it.
func (rt *Runtime) Reconcile(ctx context.Context, _ db.Job) error {
	if rt.p.Docker == nil {
		return queue.Permanent(errNoDocker)
	}
	q, dk, cfg, log := rt.d.Q, rt.p.Docker, rt.d.Config, rt.log
	live, err := q.ListLiveDeployments(ctx)
	if err != nil {
		return fmt.Errorf("list live deployments: %w", err)
	}
	apps, err := q.ListAllApps(ctx)
	if err != nil {
		return fmt.Errorf("list apps: %w", err)
	}

	// 1. Traefik on every project network that has a live app.
	connected := map[uuid.UUID]bool{}
	for _, l := range live {
		if connected[l.ProjectID] {
			continue
		}
		connected[l.ProjectID] = true
		net := dockerx.NetworkName(l.ProjectID.String())
		if err := dk.ConnectNetwork(ctx, cfg.TraefikContainer, net); err != nil {
			log.Warn("reconcile: could not connect traefik to a project network", "network", net, "err", err)
		}
	}

	// 2. A live deployment's container must exist and run. Report only.
	for _, l := range live {
		name := l.ContainerName.String
		st, err := dk.InspectState(ctx, name)
		switch {
		case err != nil:
			log.Warn("reconcile: could not inspect a live container", "container", name, "err", err)
		case name == "" || !st.Exists:
			log.Warn("reconcile: a live app has no container; redeploy or promote it", "app", l.AppSlug, "container", name)
		case !st.Running:
			log.Warn("reconcile: a live app's container is not running", "app", l.AppSlug, "container", name, "status", st.Status)
		}
	}

	// 2b. A route that points at another container than the live deployment's
	// (a cutover whose commit result was lost: the route moved, the rows did not)
	// goes back to the live container, if that container runs. A route that
	// already points at it is rewritten in the current format (see below).
	if rs, err := rt.p.Router.List(ctx); err == nil {
		onRoute := map[string]bool{}
		for _, r := range rs {
			onRoute[r.AppSlug] = true
		}
		for _, l := range live {
			name := l.ContainerName.String
			if !onRoute[l.AppSlug] || name == "" {
				continue
			}
			// A route that already points at the live container is rewritten
			// too: the writer skips a byte-identical file, so this only does
			// something when the route format changed (for example, a new address),
			// and every route follows without a redeploy.
			rt.repointRoute(ctx, l.AppID)
		}
	}

	// 3. Route files with no matching active app.
	active := map[string]bool{}
	for _, a := range apps {
		if a.Status == string(contracts.AppActive) {
			active[a.Slug] = true
		}
	}
	routes, err := rt.p.Router.List(ctx)
	if err != nil {
		return fmt.Errorf("list routes: %w", err)
	}
	for _, r := range routes {
		if active[r.AppSlug] {
			continue
		}
		if err := rt.p.Router.Remove(ctx, r.AppSlug); err != nil {
			log.Warn("reconcile: could not remove a stale route", "app", r.AppSlug, "err", err)
			continue
		}
		log.Info("reconcile: removed a route with no active app", "app", r.AppSlug)
	}

	// 4. Leftover app containers (a crash between steps, or an old version
	// whose grace period was cut short by a restart).
	cs, err := dk.ListByLabel(ctx, map[string]string{contracts.LabelApp: ""})
	if err != nil {
		return fmt.Errorf("list app containers: %w", err)
	}
	for _, c := range cs {
		if contracts.LabelValueOf(c.Labels, contracts.LabelProbe) == "1" {
			continue
		}
		// A release-command container is not an app container: the
		// startup sweep of one-shots removes one a crash left behind.
		if contracts.LabelValueOf(c.Labels, contracts.LabelRelease) == "1" {
			continue
		}
		rt.reconcileContainer(ctx, c)
	}

	// 5. Leftover probes.
	rt.reconcileProbes(ctx)
	return nil
}

// repointRoute points an app's route back at its live container. It takes the
// app lock the deploy, promote and delete jobs use, and skips the app if that
// is held: a deploy between its route write and its commit would otherwise have
// its new route undone. Everything is read again under the lock.
func (rt *Runtime) repointRoute(ctx context.Context, appID uuid.UUID) {
	log := rt.log
	lctx, unlock, ok, err := keylock.TryLock(ctx, rt.d.Pool, "deploy:"+appID.String())
	if err != nil {
		log.Warn("reconcile: could not try the app lock", "app", appID, "err", err)
		return
	}
	if !ok {
		log.Info("reconcile: an app is busy, its route is left to the running job", "app", appID)
		return
	}
	defer unlock()
	ctx = lctx
	live, err := rt.d.Q.ListLiveDeployments(ctx)
	if err != nil {
		log.Warn("reconcile: could not read the live deployments", "err", err)
		return
	}
	apps, err := rt.d.Q.ListAllApps(ctx)
	if err != nil {
		log.Warn("reconcile: could not read the apps", "err", err)
		return
	}
	for _, a := range apps {
		if a.ID == appID && a.Status != string(contracts.AppActive) {
			return // deleting or deleted: its route must not come back
		}
	}
	rs, err := rt.p.Router.List(ctx)
	if err != nil {
		return
	}
	for _, l := range live {
		name := l.ContainerName.String
		if l.AppID != appID || name == "" {
			continue
		}
		for _, r := range rs {
			if r.AppSlug != l.AppSlug {
				continue
			}
			if r.ContainerName == name {
				// Already pointing at the live container: rewrite it in the current format.
				if err := rt.p.Router.Write(ctx, l.AppSlug, name, int(l.Port)); err != nil {
					log.Warn("reconcile: could not refresh a route", "app", l.AppSlug, "err", err)
				}
				continue
			}
			if st, err := rt.p.Docker.InspectState(ctx, name); err != nil || !st.Exists || !st.Running {
				continue
			}
			if err := rt.p.Router.Write(ctx, l.AppSlug, name, int(l.Port)); err != nil {
				log.Warn("reconcile: could not point a route at its live container", "app", l.AppSlug, "err", err)
				continue
			}
			log.Info("reconcile: pointed a route back at the live container", "app", l.AppSlug, "container", name)
		}
	}
}

// reconcileContainer removes an app container whose deployment is over.
func (rt *Runtime) reconcileContainer(ctx context.Context, c dockerx.ContainerInfo) {
	log := rt.log
	id, err := uuid.Parse(contracts.LabelValueOf(c.Labels, contracts.LabelDeployment))
	if err != nil {
		log.Info("reconcile: leaving a container with no deployment label alone", "container", c.Name)
		return
	}
	dep, err := rt.d.Q.GetDeploymentBrief(ctx, id)
	missing := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !missing {
		log.Warn("reconcile: could not look up a deployment", "container", c.Name, "err", err)
		return
	}
	remove := missing
	if !missing {
		switch dep.Status {
		case string(contracts.DeploymentFailed), string(contracts.DeploymentSuperseded), string(contracts.DeploymentCancelled):
			// Superseded containers get the grace period before they go.
			remove = dep.FinishedAt == nil || time.Since(*dep.FinishedAt) > rt.d.Config.DeployGrace
		}
	}
	if !remove {
		return
	}
	why := "its deployment is " + dep.Status
	if missing {
		why = "its deployment no longer exists"
	}
	log.Info("reconcile: removing a leftover container", "container", c.Name, "why", why)
	if err := rt.p.Docker.Stop(ctx, c.Name, 10*time.Second); err != nil {
		log.Warn("reconcile: stop failed", "container", c.Name, "err", err)
	}
	if err := rt.p.Docker.Remove(ctx, c.Name); err != nil {
		log.Warn("reconcile: remove failed", "container", c.Name, "err", err)
	}
}

// reconcileProbes removes probes that outlived any health timeout.
func (rt *Runtime) reconcileProbes(ctx context.Context) {
	ps, err := rt.p.Docker.ListByLabel(ctx, map[string]string{contracts.LabelProbe: "1"})
	if err != nil {
		rt.log.Warn("reconcile: could not list probes", "err", err)
		return
	}
	inflight := int64(-1)
	for _, p := range ps {
		st, err := rt.p.Docker.InspectState(ctx, p.Name)
		if err != nil || !st.Exists {
			continue
		}
		stale := !st.StartedAt.IsZero() && time.Since(st.StartedAt) > probeMaxAge
		if st.StartedAt.IsZero() && !st.Running {
			// Created but never started: only a leftover if no deploy is in progress.
			if inflight < 0 {
				if n, err := rt.d.Q.CountInflightDeployments(ctx); err == nil {
					inflight = n
				}
			}
			stale = inflight == 0
		}
		if !stale {
			continue
		}
		rt.log.Info("reconcile: removing a leftover probe", "container", p.Name)
		if err := rt.p.Docker.Remove(ctx, p.Name); err != nil {
			rt.log.Warn("reconcile: remove probe failed", "container", p.Name, "err", err)
		}
	}
}
