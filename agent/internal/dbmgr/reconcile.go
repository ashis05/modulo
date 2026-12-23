package dbmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// stuckAfter is how long a creating, restarting or deleting row may have no
// queued or running job before reconcile queues the job again.
const stuckAfter = 5 * time.Minute

// VolumeMissingMessage is databases.error when the data volume is gone. The
// database is never recreated empty: an empty database behind the same URL
// would hide the data loss.
const VolumeMissingMessage = "The data volume is missing. Not recreating an empty database; ask an admin."

// reconStore is the part of *db.Queries reconcile uses.
type reconStore interface {
	ListDatabasesForReconcile(ctx context.Context) ([]db.Database, error)
	ListOpenDatabases(ctx context.Context) ([]db.Database, error)
	GetDatabase(ctx context.Context, id uuid.UUID) (db.Database, error)
	SetDatabaseHealth(ctx context.Context, arg db.SetDatabaseHealthParams) (int64, error)
	TransitionDatabaseStatus(ctx context.Context, arg db.TransitionDatabaseStatusParams) (int64, error)
	ClearDatabaseRotationMarker(ctx context.Context, arg db.ClearDatabaseRotationMarkerParams) (int64, error)
	InsertAudit(ctx context.Context, arg db.InsertAuditParams) error
	LatestDatabaseJob(ctx context.Context, arg db.LatestDatabaseJobParams) (db.LatestDatabaseJobRow, error)
	InsertJobForDatabaseIfNone(ctx context.Context, arg db.InsertJobForDatabaseIfNoneParams) (int64, error)
}

// Orphans are database containers and volumes that no row owns. Reconcile
// reports them and never deletes them (rule: only database_delete removes data).
type Orphans struct {
	Containers []string
	Volumes    []string
}

// reconciler is the database half of the reconcile job.
type reconciler struct {
	*Service
	rs  reconStore
	now func() time.Time
	// Orphans is what the last Run found.
	Orphans Orphans
}

// Reconcile is the database hook of the reconcile job: restart a stopped
// container, recreate a missing one only when its volume exists, repair a
// half-finished password rotation, requeue stuck lifecycle jobs and report
// orphans. It never deletes anything. Databases are the one exception to
// "reconcile never starts anything": a rebooted host or a stopped container
// must not leave a database down.
func Reconcile(ctx context.Context, d deps.Deps) error {
	if d.Docker == nil || d.Q == nil {
		return nil
	}
	// One pass at a time in this process: a second one (a queued job while the
	// last still works on a stuck database) would only repeat its waiting.
	if !reconcileRunning.TryLock() {
		return nil
	}
	defer reconcileRunning.Unlock()
	r := &reconciler{Service: NewService(d), rs: d.Q, now: time.Now}
	return r.Run(ctx)
}

var reconcileRunning sync.Mutex

// Run does one pass. A problem with one database is logged and does not stop
// the others; the errors come back joined.
func (r *reconciler) Run(ctx context.Context) error {
	// Docker is listed before the rows, so a database created in between is
	// never reported as an orphan.
	containers, cerr := r.Docker.ListByLabel(ctx, map[string]string{contracts.LabelDatabase: ""})
	volumes, verr := r.Docker.VolumeSizes(ctx, contracts.LabelDatabase)

	rows, err := r.rs.ListDatabasesForReconcile(ctx)
	if err != nil {
		return fmt.Errorf("list databases: %w", err)
	}
	var errs []error
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := r.one(ctx, row); err != nil {
			r.log().Error("database reconcile failed", "database_id", row.ID, "err", err)
			errs = append(errs, fmt.Errorf("database %s: %w", row.ID, err))
		}
	}
	open, err := r.rs.ListOpenDatabases(ctx)
	if err != nil {
		errs = append(errs, fmt.Errorf("list open databases: %w", err))
	}
	for _, row := range open {
		if err := r.requeue(ctx, row); err != nil {
			r.log().Error("database job requeue failed", "database_id", row.ID, "err", err)
			errs = append(errs, err)
		}
	}
	if cerr == nil && verr == nil && err == nil {
		r.report(rows, open, containers, volumes)
	} else {
		r.log().Warn("database orphan check skipped", "containers_err", cerr, "volumes_err", verr)
	}
	return errors.Join(errs...)
}

// one repairs a ready or error database.
func (r *reconciler) one(ctx context.Context, row db.Database) error {
	ctx, unlock, err := keylock.Via(ctx, r.Locker, "database:"+row.ID.String())
	if err != nil {
		return fmt.Errorf("lock: %w", err)
	}
	defer unlock()
	row, err = r.rs.GetDatabase(ctx, row.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reload: %w", err)
	}
	if row.Status != string(contracts.DatabaseReady) && row.Status != string(contracts.DatabaseError) {
		return nil // another job took it; it finishes the work
	}
	if row.SealedPassword == nil || !row.ImageRef.Valid {
		return nil // never fully created: database_create finishes it
	}

	// 1. The network and Traefik's connection to it.
	idx, err := r.AssignSubnet(ctx, row.ProjectID)
	if err != nil {
		return fmt.Errorf("subnet: %w", err)
	}
	if _, _, err := deploy.EnsureProjectNetwork(ctx, r.Docker, r.Traefik, row.ProjectID, idx); err != nil {
		return fmt.Errorf("network: %w", err)
	}

	name := row.ContainerName.String
	st, err := r.Docker.InspectState(ctx, name)
	if err != nil {
		return fmt.Errorf("inspect: %w", err)
	}
	healthy := false
	switch {
	case !st.Exists:
		// 4. Missing container.
		if err := r.recreate(ctx, &row); err != nil {
			return err
		}
		healthy = true
	case st.Running || st.Restarting:
		// 2. Running: just report.
		if err := r.setHealth(ctx, row.ID, HealthOf(st)); err != nil {
			return err
		}
		healthy = st.Running && st.Health == "healthy"
	default:
		// 3. Exists but stopped.
		if err := r.Docker.StartContainer(ctx, name); err != nil {
			return fmt.Errorf("start container: %w", err)
		}
		r.log().Info("database reconcile: started a stopped container", "database_id", row.ID)
		if err := r.setHealth(ctx, row.ID, contracts.DatabaseStarting); err != nil {
			return err
		}
	}
	if RotationPending(row) {
		return r.finishRotation(ctx, row, healthy)
	}
	return nil
}

func (r *reconciler) setHealth(ctx context.Context, id uuid.UUID, h contracts.DatabaseHealth) error {
	if _, err := r.rs.SetDatabaseHealth(ctx, db.SetDatabaseHealthParams{ID: id, Health: string(h)}); err != nil {
		return fmt.Errorf("set health: %w", err)
	}
	return nil
}

// recreate rebuilds a missing container from the row, on top of its existing
// volume. With no volume it creates nothing.
func (r *reconciler) recreate(ctx context.Context, row *db.Database) error {
	ok, err := r.Docker.VolumeExists(ctx, row.VolumeName.String)
	if err != nil {
		return fmt.Errorf("volume: %w", err)
	}
	bg := context.WithoutCancel(ctx)
	if !ok {
		if _, err := r.setStatus(bg, row.ID, str(contracts.DatabaseReady, contracts.DatabaseError), contracts.DatabaseError, VolumeMissingMessage); err != nil {
			return err
		}
		if err := r.setHealth(bg, row.ID, contracts.DatabaseMissing); err != nil {
			return err
		}
		r.log().Error("database reconcile: the data volume is missing, not recreating an empty database", "database_id", row.ID, "volume", row.VolumeName.String)
		if row.Status != string(contracts.DatabaseError) || row.Error.String != VolumeMissingMessage {
			r.sysAudit(bg, *row, "database.volume_missing")
		}
		return nil // handled: the row says what happened
	}
	spec, img, pw, err := r.SpecForRow(*row)
	if err != nil {
		return fmt.Errorf("build spec: %w", err)
	}
	if err := r.provisionContainer(ctx, *row, img, pw, spec); err != nil {
		var uh *unhealthyError
		if errors.As(err, &uh) {
			_, _ = r.setStatus(bg, row.ID, str(contracts.DatabaseReady, contracts.DatabaseError), contracts.DatabaseError, uh.msg)
			_ = r.setHealth(bg, row.ID, contracts.DatabaseUnhealthy)
			return nil // handled
		}
		_ = r.setHealth(bg, row.ID, contracts.DatabaseMissing)
		return fmt.Errorf("recreate: %w", err)
	}
	// A database that was in error because its container or volume was gone is
	// healthy again; one that is ready stays ready.
	if row.Status == string(contracts.DatabaseError) {
		if _, err := r.setStatus(ctx, row.ID, str(contracts.DatabaseError), contracts.DatabaseReady, ""); err != nil {
			return err
		}
		row.Status, row.Error = string(contracts.DatabaseReady), pgtype.Text{}
	}
	if err := r.setHealth(ctx, row.ID, contracts.DatabaseHealthy); err != nil {
		return err
	}
	r.log().Info("database reconcile: recreated a missing container on its existing volume", "database_id", row.ID)
	r.sysAudit(ctx, *row, "database.recreated")
	return nil
}

// finishRotation repairs an interrupted rotation: the row holds a new password
// the database may not accept yet. Apply it, queue the redeploys the rotation
// job had not queued (apps that already have one waiting are skipped), then
// clear the marker.
func (r *reconciler) finishRotation(ctx context.Context, row db.Database, healthy bool) error {
	if !healthy {
		if err := r.waitHealthy(ctx, row.ContainerName.String); err != nil {
			var uh *unhealthyError
			if errors.As(err, &uh) {
				return errors.New("the database is not healthy; the rotation is applied on the next reconcile")
			}
			return err
		}
	}
	if err := r.ApplyAppPassword(ctx, row); err != nil {
		return fmt.Errorf("apply the pending password: %w", err)
	}
	if err := r.redeployLinked(ctx, row, uuid.Nil); err != nil {
		return err
	}
	n, err := r.rs.ClearDatabaseRotationMarker(ctx, db.ClearDatabaseRotationMarkerParams{ID: row.ID, Marker: RotationMarker})
	if err != nil {
		return fmt.Errorf("clear rotation marker: %w", err)
	}
	if n > 0 {
		r.sysAudit(ctx, row, "database.password_rotated")
	}
	return nil
}

// requeue queues the lifecycle job of a creating, restarting, deleting or renaming row
// whose job is gone (a crash lost it, or it failed for good) and which has been
// still for stuckAfter.
func (r *reconciler) requeue(ctx context.Context, row db.Database) error {
	if r.now().Sub(row.UpdatedAt) < stuckAfter {
		return nil
	}
	var typ contracts.JobType
	switch contracts.DatabaseStatus(row.Status) {
	case contracts.DatabaseCreating:
		typ = contracts.JobDatabaseCreate
	case contracts.DatabaseRestarting:
		typ = contracts.JobDatabaseRestart
	case contracts.DatabaseDeleting:
		typ = contracts.JobDatabaseDelete
	case contracts.DatabaseRenaming:
		// A rename that an agent restart or a lost lock stranded: the database may
		// be down. database_rename starts over from the untouched old volume (see
		// rename.go), so queueing it again is the recovery. It needs the admin who
		// queued it; there is no one to fall back on.
		typ = contracts.JobDatabaseRename
	default:
		return nil
	}
	var requester uuid.NullUUID
	last, err := r.rs.LatestDatabaseJob(ctx, db.LatestDatabaseJobParams{Type: string(typ), DatabaseID: row.ID.String()})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if typ == contracts.JobDatabaseCreate {
			requester = row.CreatedBy
		}
	case err != nil:
		return fmt.Errorf("find the last job: %w", err)
	case last.Status == "queued" || last.Status == "running":
		return nil
	default:
		requester = last.RequestedBy
	}
	if !requester.Valid && !(typ == contracts.JobDatabaseCreate && row.CreatedVia == string(contracts.DatabaseViaModuloYml) && row.SourceAppID.Valid) {
		// Without a requester the agent's role re-check would refuse the job.
		r.log().Warn("database reconcile: a stuck row has no requester to repeat its job", "database_id", row.ID, "status", row.Status)
		return nil
	}
	payload, _ := json.Marshal(contracts.DatabasePayload{DatabaseID: row.ID.String()})
	_, err = r.rs.InsertJobForDatabaseIfNone(ctx, db.InsertJobForDatabaseIfNoneParams{
		Type: string(typ), Payload: payload, ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true}, RequestedBy: requester,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // one is already waiting
	}
	if err != nil {
		return fmt.Errorf("queue %s: %w", typ, err)
	}
	r.log().Info("database reconcile: requeued a stuck job", "database_id", row.ID, "type", string(typ))
	return nil
}

// report finds containers and volumes no row owns, logs them and keeps them in
// r.Orphans for the platform screen. It never deletes.
func (r *reconciler) report(ready, open []db.Database, containers []dockerx.ContainerInfo, volumes map[string]int64) {
	ids, vols := map[string]bool{}, map[string]bool{}
	for _, row := range append(append([]db.Database(nil), ready...), open...) {
		ids[row.ID.String()] = true
		vols[row.VolumeName.String] = true
	}
	var o Orphans
	for _, c := range containers {
		if !ids[contracts.LabelValueOf(c.Labels, contracts.LabelDatabase)] {
			o.Containers = append(o.Containers, c.Name)
		}
	}
	for v := range volumes {
		if !vols[v] {
			o.Volumes = append(o.Volumes, v)
		}
	}
	sort.Strings(o.Containers)
	sort.Strings(o.Volumes)
	r.Orphans = o
	for _, n := range o.Containers {
		r.log().Warn("database reconcile: a database container has no database row (not deleted)", "container", n)
	}
	for _, n := range o.Volumes {
		r.log().Warn("database reconcile: a database volume has no database row (not deleted)", "volume", n)
	}
}

// setStatus is Service.transition over reconcile's own store.
func (r *reconciler) setStatus(ctx context.Context, id uuid.UUID, from []string, to contracts.DatabaseStatus, msg string) (bool, error) {
	n, err := r.rs.TransitionDatabaseStatus(ctx, db.TransitionDatabaseStatusParams{
		ID: id, FromStatuses: from, ToStatus: string(to), Error: pgtype.Text{String: msg, Valid: msg != ""},
	})
	if err != nil {
		return false, fmt.Errorf("set status %s: %w", to, err)
	}
	return n > 0, nil
}

// sysAudit writes an audit row for something reconcile did (no actor).
func (r *reconciler) sysAudit(ctx context.Context, row db.Database, action string) {
	meta, _ := json.Marshal(map[string]string{
		"slug": row.Slug, "kind": row.Kind, "version": row.Version, "project_id": row.ProjectID.String(), "via": "reconcile",
	})
	err := r.rs.InsertAudit(ctx, db.InsertAuditParams{
		ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true},
		Action:    action, Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: meta,
	})
	if err != nil {
		r.log().Error("audit failed", "action", action, "database_id", row.ID, "err", err)
	}
}
