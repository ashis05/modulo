// Package appdelete is the delete_app job. The panel only marks
// the app 'deleting' and queues the job; this removes everything the agent
// made for it. Every step is safe to repeat, and the apps row goes last, so a
// failure at any step leaves status 'deleting' and the queue retries the job.
package appdelete

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/hostname"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/retention"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Store is the part of db.Queries the job uses.
type Store interface {
	GetApp(ctx context.Context, id uuid.UUID) (db.GetAppRow, error)
	IsPlatformAdmin(ctx context.Context, id uuid.UUID) (bool, error)
	GetUserAccessKinds(ctx context.Context, id uuid.UUID) ([]string, error)
	GetMembershipRole(ctx context.Context, arg db.GetMembershipRoleParams) (db.GetMembershipRoleRow, error)
	ListAppDeploymentIDs(ctx context.Context, appID uuid.UUID) ([]uuid.UUID, error)
	ListAppImageRefs(ctx context.Context, appID uuid.UUID) ([]string, error)
	CountInflightDeploymentsForProject(ctx context.Context, arg db.CountInflightDeploymentsForProjectParams) (int64, error)
	GetDeploymentWithApp(ctx context.Context, id uuid.UUID) (db.GetDeploymentWithAppRow, error)
	ClearProjectSubnet(ctx context.Context, id uuid.UUID) error
	DeleteApp(ctx context.Context, id uuid.UUID) (int64, error)
	InsertAudit(ctx context.Context, arg db.InsertAuditParams) error
}

var _ Store = (*db.Queries)(nil)

// Registry is the slice of the registry API the job uses (retention.Registry).
type Registry interface {
	Lookup(ctx context.Context, repo, tag string) (retention.Manifest, bool, error)
	DeleteManifest(ctx context.Context, repo, digest string) error
}

// Locker serialises work per app. The deploy job takes the same lock.
type Locker interface {
	LockApp(ctx context.Context, appID uuid.UUID) (unlock func(), err error)
}

// DomainCleaner removes an app's custom domains (route file, Cloudflare
// hostnames, rows). Nil means there is nothing to clean (tests).
type DomainCleaner interface {
	RemoveAllForApp(ctx context.Context, appID uuid.UUID, appSlug string, actor uuid.NullUUID) error
}

// SnapshotCleaner deletes snapshot files (implemented by snapshot.Manager).
type SnapshotCleaner interface {
	DeleteForApp(ctx context.Context, appID uuid.UUID) error
}

// Handler is the delete_app job.
type Handler struct {
	// Domains runs right after the app's own route is removed, and always
	// before the apps row goes.
	Domains DomainCleaner
	// Snapshots removes the app's snapshot files before the row goes.
	// A failure is logged and never blocks the delete; the sweeper catches leftovers.
	Snapshots SnapshotCleaner
	Store     Store
	Docker    dockerx.Docker
	Router    deploy.Router
	Notifier  deploy.Notifier
	Registry  Registry
	Locker    Locker
	Gate      *deps.Gate
	// Traefik is the container to disconnect from a project network before removing it.
	Traefik string
	Domain  string
	// HostTemplate is APP_HOST_TEMPLATE; empty means the default.
	HostTemplate string
	// Timeout bounds the whole job, because it holds the registry gate shared.
	Timeout time.Duration
	Log     *slog.Logger
}

// New builds the production handler.
func New(d deps.Deps, docker dockerx.Docker, router deploy.Router, n deploy.Notifier) *Handler {
	return &Handler{
		Store: d.Q, Docker: docker, Router: router, Notifier: n,
		Registry: &retention.Registry{Base: "http://" + d.Config.RegistryPushHost, User: d.Config.RegistryUser, Password: d.Config.RegistryPassword},
		Locker:   PoolLocker{Pool: d.Pool},
		Gate:     d.Gate, Traefik: d.Config.TraefikContainer, Domain: d.Config.AppDomain, HostTemplate: d.Config.AppHostTemplate,
		Timeout: d.Config.DeployTimeout, Log: d.Log,
	}
}

// Handle is the queue.Handler.
func (h *Handler) Handle(ctx context.Context, job db.Job) error {
	log := h.Log
	if log == nil {
		log = slog.Default()
	}
	if h.Docker == nil {
		return queue.Permanent(errors.New("the agent has no Docker client configured"))
	}
	var p contracts.DeleteAppPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(fmt.Errorf("bad delete_app payload: %w", err))
	}
	id, err := uuid.Parse(p.AppID)
	if err != nil {
		return queue.Permanent(fmt.Errorf("bad app id in payload: %w", err))
	}
	if h.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.Timeout)
		defer cancel()
	}

	app, err := h.Store.GetApp(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		log.Info("delete_app: the app is already gone", "app_id", id)
		return nil
	}
	if err != nil {
		return fmt.Errorf("load app: %w", err)
	}
	if err := h.authorize(ctx, job, app); err != nil {
		return err
	}
	if app.Status != string(contracts.AppDeleting) {
		// Never delete an app the panel did not mark: the job is a request, not a command.
		return queue.Permanent(fmt.Errorf("app %s is not marked deleting", app.Slug))
	}

	// Registry GC waits for this job, and holds back new ones, like a deploy.
	defer h.Gate.Shared()()

	// No deploy of this app runs at the same time.
	unlock, err := h.Locker.LockApp(ctx, id)
	if err != nil {
		return fmt.Errorf("lock app: %w", err)
	}
	defer unlock()

	if err := h.run(ctx, job, app, log); err != nil {
		return err
	}
	log.Info("app deleted", "app", app.Slug, "project_id", app.ProjectID)
	return nil
}

// authorize is the role re-check. The queue checks it too, but only
// when the job has a requester; a delete must always have one.
func (h *Handler) authorize(ctx context.Context, job db.Job, app db.GetAppRow) error {
	if !job.RequestedBy.Valid {
		return queue.Permanent(errors.New("delete_app has no requester"))
	}
	if job.ProjectID.Valid && job.ProjectID.UUID != app.ProjectID {
		return queue.Permanent(errors.New("delete_app job and app are in different projects"))
	}
	access, err := authz.CheckSignIn(ctx, h.Store, job.RequestedBy.UUID)
	if err != nil {
		return err
	}
	if access != authz.AccessAllowed {
		return queue.Permanent(errors.New("forbidden: the requester is blocked or no longer on the allowlist"))
	}
	admin, err := h.Store.IsPlatformAdmin(ctx, job.RequestedBy.UUID)
	if errors.Is(err, pgx.ErrNoRows) {
		return queue.Permanent(errors.New("the requester no longer exists"))
	}
	if err != nil {
		return fmt.Errorf("check platform admin: %w", err)
	}
	role := ""
	row, err := h.Store.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: app.ProjectID, UserID: job.RequestedBy.UUID})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("check membership: %w", err)
	default:
		role = row.Role
	}
	if !authz.Allowed(role, admin, "app.manage") {
		return queue.Permanent(errors.New("forbidden: the requester may not delete this app"))
	}
	return nil
}

func (h *Handler) run(ctx context.Context, job db.Job, app db.GetAppRow, log *slog.Logger) error {
	// 1. The hostname stops routing first. The route file is app-<slug>.yml in
	//    the flat dynamic dir; the router never touches panel.yml.
	if err := h.Router.Remove(ctx, app.Slug); err != nil {
		return fmt.Errorf("remove route: %w", err)
	}
	if h.Domains != nil { // custom domains: route and Cloudflare cleanup, before the row goes
		if err := h.Domains.RemoveAllForApp(ctx, app.ID, app.Slug, job.RequestedBy); err != nil {
			return fmt.Errorf("remove custom domains: %w", err)
		}
	}

	// 2. Containers: the app's own (by label) and any probe left behind.
	if err := h.removeContainers(ctx, map[string]string{contracts.LabelApp: app.Slug}, log); err != nil {
		return err
	}
	if err := h.removeProbes(ctx, app); err != nil {
		return err
	}

	// 3. Registry tags, then the local copies. Blobs wait for the weekly GC.
	refs, err := h.Store.ListAppImageRefs(ctx, app.ID)
	if err != nil {
		return fmt.Errorf("list images: %w", err)
	}
	if err := h.deleteImages(ctx, refs, log); err != nil {
		return err
	}

	// 4. The project network, if nothing else of the project is using it.
	if err := h.removeNetwork(ctx, app, log); err != nil {
		return err
	}

	// 5. Tell GitHub the live deployment is gone (best effort), write the
	//    audit entry, and delete the row. Builds, deployments, log lines and
	//    app-level env vars go with it by ON DELETE CASCADE.
	h.markInactive(ctx, app, log)
	meta, _ := json.Marshal(map[string]string{"slug": app.Slug, "project_id": app.ProjectID.String()})
	if err := h.Store.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: uuid.NullUUID{UUID: app.ProjectID, Valid: true},
		Action: "app.deleted", Target: pgtype.Text{String: app.Slug, Valid: true}, Metadata: meta,
	}); err != nil {
		return fmt.Errorf("write audit entry: %w", err)
	}
	if h.Snapshots != nil {
		if err := h.Snapshots.DeleteForApp(ctx, app.ID); err != nil {
			log.Warn("snapshot files of the app could not be listed (the sweeper removes them)", "app_id", app.ID)
		}
	}
	if _, err := h.Store.DeleteApp(ctx, app.ID); err != nil {
		return fmt.Errorf("delete app row: %w", err)
	}
	return nil
}

// removeProbes removes health-check probes left by this app's deployments.
// Probes carry the project and deployment labels, not the app's.
func (h *Handler) removeProbes(ctx context.Context, app db.GetAppRow) error {
	ids, err := h.Store.ListAppDeploymentIDs(ctx, app.ID)
	if err != nil {
		return fmt.Errorf("list deployments: %w", err)
	}
	mine := make(map[string]bool, len(ids))
	for _, id := range ids {
		mine[id.String()] = true
	}
	probes, err := h.Docker.ListByLabel(ctx, map[string]string{contracts.LabelProbe: "1", contracts.LabelProject: app.ProjectID.String()})
	if err != nil {
		return fmt.Errorf("list probes: %w", err)
	}
	for _, c := range probes {
		if !mine[contracts.LabelValueOf(c.Labels, contracts.LabelDeployment)] {
			continue
		}
		if err := h.Docker.Remove(ctx, c.Name); err != nil {
			return fmt.Errorf("remove probe %s: %w", c.Name, err)
		}
	}
	return nil
}

func (h *Handler) removeContainers(ctx context.Context, labels map[string]string, log *slog.Logger) error {
	cs, err := h.Docker.ListByLabel(ctx, labels)
	if err != nil {
		return fmt.Errorf("list containers: %w", err)
	}
	for _, c := range cs {
		if err := h.Docker.Stop(ctx, c.Name, 10*time.Second); err != nil {
			return fmt.Errorf("stop %s: %w", c.Name, err)
		}
		if err := h.Docker.Remove(ctx, c.Name); err != nil {
			return fmt.Errorf("remove %s: %w", c.Name, err)
		}
		log.Info("container removed", "container", c.Name)
	}
	return nil
}

// deleteImages deletes each tag's manifest from the registry (which untags
// every tag on that digest) and removes the daemon's copy.
func (h *Handler) deleteImages(ctx context.Context, refs []string, log *slog.Logger) error {
	done := map[string]bool{}
	for _, ref := range refs {
		repo, tag, ok := retention.SplitRef(ref)
		if !ok {
			log.Warn("skipping an unparsable image ref")
			continue
		}
		m, found, err := h.Registry.Lookup(ctx, repo, tag)
		if err != nil {
			return fmt.Errorf("look up %s: %w", ref, err)
		}
		if found && !done[repo+"@"+m.Digest] {
			if err := h.Registry.DeleteManifest(ctx, repo, m.Digest); err != nil {
				return fmt.Errorf("delete manifest of %s: %w", ref, err)
			}
			done[repo+"@"+m.Digest] = true
		}
		if err := h.Docker.RemoveImage(ctx, ref); err != nil {
			log.Warn("remove local image failed", "ref", ref, "err", err)
		}
	}
	return nil
}

// removeNetwork removes proj_<id> when no container of the project is left and
// no other app of the project has a deployment about to start. Traefik is
// disconnected first, or the removal would fail.
func (h *Handler) removeNetwork(ctx context.Context, app db.GetAppRow, log *slog.Logger) error {
	removed, err := deploy.RemoveProjectNetworkIfUnused(ctx, h.Docker, h.Store, h.Traefik, app.ProjectID, app.ID)
	if err != nil {
		return err
	}
	if removed {
		log.Info("project network removed", "network", dockerx.NetworkName(app.ProjectID.String()))
	}
	return nil
}

// markInactive tells GitHub the live deployment is over. Best effort.
func (h *Handler) markInactive(ctx context.Context, app db.GetAppRow, log *slog.Logger) {
	if h.Notifier == nil || !app.CurrentDeploymentID.Valid {
		return
	}
	bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	d, err := h.Store.GetDeploymentWithApp(bg, app.CurrentDeploymentID.UUID)
	if err != nil {
		return
	}
	if err := h.Notifier.Superseded(bg, d, "https://"+hostname.AppHost(h.HostTemplate, app.Slug, h.Domain)); err != nil {
		log.Warn("marking the GitHub deployment inactive failed", "err", err)
	}
}
