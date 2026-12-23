package dbmgr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// HandleDelete is the database_delete job: the ONLY code in this package that
// removes a container together with its volumes, or a database volume. The job
// is a request, not a command: the row must already be 'deleting' (the panel
// marked it after a typed confirmation) and the requester must hold
// database.delete. Every step is safe to repeat, the row goes last, and any
// failure leaves 'deleting' for the queue to retry.
func (s *Service) HandleDelete(ctx context.Context, job db.Job) error {
	ctx, row, unlock, err := s.load(ctx, job, "database_delete")
	if err != nil || unlock == nil {
		return err
	}
	defer unlock()
	if err := s.authorize(ctx, job, row, "database.delete"); err != nil {
		return err
	}
	if row.Status != string(contracts.DatabaseDeleting) {
		return queue.Permanent(fmt.Errorf("database %s is not marked deleting", row.Slug))
	}
	finalMode, backupID, blocked, err := s.finalBackup(ctx, job, row)
	if err != nil || blocked {
		return err
	}
	return s.destroy(ctx, row, job.RequestedBy, "", finalMode, backupID)
}

// destroy removes a database that is already marked 'deleting': logins, container,
// labelled volume, the project network if nothing is left, the audit entry, and
// the row last. Every step is safe to repeat. via names a system caller ("" for
// the database_delete job) and goes into the audit entry.
func (s *Service) destroy(ctx context.Context, row db.Database, actor uuid.NullUUID, via, finalMode string, backupID uuid.UUID) error {
	// Desktop access: end every login first, so nobody holds a session while the data goes.
	if s.Revoker != nil {
		if err := s.Revoker.RevokeAllForDatabase(ctx, row.ID.String()); err != nil {
			return fmt.Errorf("revoke desktop logins: %w", err)
		}
	}
	name := row.ContainerName.String
	if err := s.Docker.Stop(ctx, name, 30*time.Second); err != nil {
		return fmt.Errorf("stop container: %w", err)
	}
	if err := s.Docker.Remove(ctx, name); err != nil {
		return fmt.Errorf("remove container: %w", err)
	}
	// Only a volume that carries this database's label can go.
	if err := s.Docker.RemoveVolume(ctx, row.VolumeName.String, map[string]string{contracts.LabelDatabase: row.ID.String()}); err != nil {
		return fmt.Errorf("remove volume: %w", err)
	}
	// A rename that was interrupted (the row was 'renaming' when the delete was
	// marked) may have left a new container, copy helper and volume. Same label
	// guard; the row's own names are never touched here.
	if err := s.removeRenameLeftovers(ctx, row); err != nil {
		return err
	}
	if _, err := deploy.RemoveProjectNetworkIfUnused(ctx, s.Docker, s.Store, s.Traefik, row.ProjectID, uuid.Nil); err != nil {
		return fmt.Errorf("free project network: %w", err)
	}
	meta := map[string]string{"slug": row.Slug, "kind": row.Kind, "project_id": row.ProjectID.String(), "final_backup": finalMode}
	if via != "" {
		meta["via"] = via
	}
	if backupID != uuid.Nil {
		meta["backup_id"] = backupID.String()
	}
	if finalMode != finalNone {
		// The bucket is the project's own: its objects are never deleted here.
		meta["bucket_objects"] = "kept"
	}
	metaJSON, _ := json.Marshal(meta)
	if err := s.Store.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: actor, ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true},
		Action: "database.deleted", Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: metaJSON,
	}); err != nil {
		return fmt.Errorf("write audit entry: %w", err)
	}
	if s.Snapshots != nil {
		if err := s.Snapshots.DeleteForDatabase(ctx, row.ID); err != nil {
			s.log().Warn("snapshot files of the database could not be listed (the sweeper removes them)", "database_id", row.ID)
		}
	}
	// Links, requests and grants go with the row (ON DELETE CASCADE).
	if _, err := s.Store.DeleteDatabase(ctx, row.ID); err != nil {
		return fmt.Errorf("delete database row: %w", err)
	}
	s.log().Info("database deleted", "database_id", row.ID, "project_id", row.ProjectID)
	return nil
}

// Values of final_backup in the database.deleted audit entry.
const (
	finalNone    = "none"    // the project has no usable target, or Redis without include_redis
	finalTaken   = "taken"   // a final backup finished before anything was stopped
	finalSkipped = "skipped" // the owner typed "no backup"
)

// finalBackup runs before anything is stopped. It returns how the delete
// goes on: mode for the audit entry, the backup's id, and blocked when the delete
// stopped (the job's result is then the returned error). An error with blocked
// false means retry the job; nothing was touched.
//
// The decision whether a backup is needed is the agent's own, from the project's
// target; the payload only says whether the owner chose to skip it, and that
// choice is re-checked against backup.manage.
func (s *Service) finalBackup(ctx context.Context, job db.Job, row db.Database) (mode string, id uuid.UUID, blocked bool, err error) {
	if s.Final == nil {
		return finalNone, uuid.Nil, false, nil
	}
	applies, err := s.Final.FinalApplies(ctx, row)
	if err != nil {
		return "", uuid.Nil, false, fmt.Errorf("check final backup: %w", err)
	}
	if !applies {
		return finalNone, uuid.Nil, false, nil
	}
	var p contracts.DatabaseDeletePayload
	_ = json.Unmarshal(job.Payload, &p)
	if p.FinalBackup == contracts.FinalBackupSkip {
		if err := s.authorize(ctx, job, row, "backup.manage"); err != nil {
			return "", uuid.Nil, false, err
		}
		return finalSkipped, uuid.Nil, false, nil
	}
	id, code, err := s.Final.TakeFinal(ctx, job, row)
	if err != nil {
		return "", uuid.Nil, false, fmt.Errorf("final backup: %w", err)
	}
	if code == "" {
		return finalTaken, id, false, nil
	}
	if ctx.Err() != nil {
		// The agent is stopping: not a failed backup. The job is retried.
		return "", uuid.Nil, false, ctx.Err()
	}
	return "", uuid.Nil, true, s.blockDelete(ctx, job, row, code)
}

// blockDelete ends a delete the final backup refused: the row goes back to ready
// (or error when its container is down), delete_blocked_code says why, the audit
// log records it, and the job ends as a permanent failure so the queue stops.
func (s *Service) blockDelete(ctx context.Context, job db.Job, row db.Database, code string) error {
	to := contracts.DatabaseReady
	if st, err := s.Docker.InspectState(ctx, row.ContainerName.String); err != nil || !st.Exists || !st.Running {
		to = contracts.DatabaseError
	}
	n, err := s.Store.BlockDatabaseDelete(ctx, db.BlockDatabaseDeleteParams{ID: row.ID, Status: string(to), DeleteBlockedCode: pgtype.Text{String: code, Valid: true}})
	if err != nil {
		return fmt.Errorf("record blocked delete: %w", err)
	}
	if n > 0 {
		meta, _ := json.Marshal(map[string]string{"slug": row.Slug, "code": code, "project_id": row.ProjectID.String()})
		if err := s.Store.InsertAudit(ctx, db.InsertAuditParams{
			ActorID: job.RequestedBy, ProjectID: uuid.NullUUID{UUID: row.ProjectID, Valid: true},
			Action: "database.delete_blocked", Target: pgtype.Text{String: row.Slug, Valid: true}, Metadata: meta,
		}); err != nil {
			s.log().Warn("delete_blocked audit failed", "database_id", row.ID)
		}
	}
	s.log().Info("database delete blocked: the final backup failed", "database_id", row.ID, "code", code)
	return queue.Permanent(fmt.Errorf("delete stopped: the final backup failed (%s)", code))
}

// RemoveRestoreScratch deletes the empty scratch database that ONE failed
// restore created, as a system cleanup of the agent's own artifact: it
// does not need database.delete, because the restore job that calls it is the
// one that made the database. It still goes through the same removal as
// database_delete (logins, container, labelled volume, network, audit, row).
//
// It refuses anything that is not exactly that database: the id, the project
// and the slug the restore gave it must all match. A database that is already
// gone is success. actor is the restore's requester, recorded in the audit.
func (s *Service) RemoveRestoreScratch(ctx context.Context, id, projectID uuid.UUID, slug string, actor uuid.NullUUID) error {
	if s.Docker == nil {
		return errors.New("the agent has no Docker client configured")
	}
	lctx, unlock, err := keylock.Via(ctx, s.Locker, "database:"+id.String())
	if err != nil {
		return fmt.Errorf("lock database: %w", err)
	}
	defer unlock()
	row, err := s.Store.GetDatabase(lctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load database: %w", err)
	}
	if row.ProjectID != projectID || row.Slug != slug {
		return fmt.Errorf("refusing to remove %s: not the restore's scratch database", id)
	}
	if row.Status != string(contracts.DatabaseDeleting) {
		n, err := s.Store.TransitionDatabaseStatus(lctx, db.TransitionDatabaseStatusParams{
			ID: id, ToStatus: string(contracts.DatabaseDeleting),
			FromStatuses: []string{string(contracts.DatabaseCreating), string(contracts.DatabaseReady), string(contracts.DatabaseRestarting), string(contracts.DatabaseError)},
		})
		if err != nil {
			return fmt.Errorf("mark deleting: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("refusing to remove %s: its status changed", id)
		}
		row.Status = string(contracts.DatabaseDeleting)
	}
	return s.destroy(lctx, row, actor, "restore_scratch", finalNone, uuid.Nil)
}

// removeRenameVolume removes the NEW volume a database_rename made (or left behind
// by a failed attempt): the copy, never the original. It is here because this file
// is the only one allowed to remove volumes (TestOnlyDeleteGoRemoves), and it keeps
// the same guard: the volume must carry this database's label, so a volume that is
// not this database's is refused. The original carries that label too, so the label
// alone does not protect it: a second guard refuses the volume the row currently
// names (before the switch that is the original, and the data in use).
func (s *Service) removeRenameVolume(ctx context.Context, row db.Database, volume string) error {
	if volume == "" || volume == row.VolumeName.String {
		return fmt.Errorf("refusing to remove volume %q: it is the database's own volume", volume)
	}
	return s.Docker.RemoveVolume(ctx, volume, map[string]string{contracts.LabelDatabase: row.ID.String()})
}

// removeRenameLeftovers is destroy's share of a delete that finds a database that
// was being renamed: the NEW container, copy helpers and volume the rename made
// under the names the agent's settings give this id. They carry the database's
// label (container and volume), so a name that happens to belong to something
// else is left alone, and names equal to the row's own are skipped, so the
// original is never reached by this path (removeRenameVolume also refuses it).
func (s *Service) removeRenameLeftovers(ctx context.Context, row db.Database) error {
	container, volume, _ := s.renameTarget(row)
	if err := s.removeCopyHelpers(ctx, row.ID.String()); err != nil {
		return fmt.Errorf("remove copy helpers: %w", err)
	}
	if container != row.ContainerName.String {
		list, err := s.Docker.ListByLabel(ctx, map[string]string{contracts.LabelDatabase: row.ID.String()})
		if err != nil {
			return fmt.Errorf("list database containers: %w", err)
		}
		for _, c := range list {
			if c.Name == container {
				if err := s.Docker.RemoveKeepVolumes(ctx, container); err != nil {
					return fmt.Errorf("remove the new container: %w", err)
				}
			}
		}
	}
	if volume != row.VolumeName.String {
		if err := s.removeRenameVolume(ctx, row, volume); err != nil {
			return fmt.Errorf("remove the new volume: %w", err)
		}
	}
	return nil
}
