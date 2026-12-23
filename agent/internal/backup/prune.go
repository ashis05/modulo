package backup

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Prune is the backup_prune job: retention for one database. It keeps the newest
// 7 daily, 4 weekly and 3 manual backups with status done, deletes the objects of
// the rest and marks their rows pruned. "final" backups are never listed. It
// deletes only keys that are in a backups row of this database, never a listing
// of the bucket. A delete that fails leaves the row done with error_code
// prune_failed, and the next pass tries again. Failed rows older than 30 days
// leave the table. A system job: it has no requester and no role to check.
func (s *Service) Prune(ctx context.Context, job db.Job) error {
	var p contracts.BackupPrunePayload
	if json.Unmarshal(job.Payload, &p) != nil {
		return queue.Permanent(errors.New("backup_prune: bad payload"))
	}
	dbid, err := uuid.Parse(p.DatabaseID)
	if err != nil {
		return queue.Permanent(errors.New("backup_prune: bad database id"))
	}
	// Old failed rows go whether or not the bucket is reachable.
	if _, err := s.DB.DeleteOldFailedBackups(ctx, dbid); err != nil {
		return errors.New("delete old failed backups failed")
	}
	var items []Item
	var project uuid.UUID
	for _, kind := range []contracts.BackupKind{contracts.BackupDaily, contracts.BackupWeekly, contracts.BackupManual} {
		rows, err := s.DB.ListPrunableBackups(ctx, db.ListPrunableBackupsParams{DatabaseID: dbid, Kind: string(kind)})
		if err != nil {
			return errors.New("list backups failed")
		}
		for _, r := range rows {
			if !r.ObjectKey.Valid || r.ObjectKey.String == "" {
				continue
			}
			project = r.ProjectID
			items = append(items, Item{ID: r.ID.String(), Key: r.ObjectKey.String, Time: r.CreatedAt, Kind: string(kind)})
		}
	}
	if len(SelectPrune(items, DefaultPolicy)) == 0 {
		return nil
	}
	if job.ProjectID.Valid && job.ProjectID.UUID != project {
		return queue.Permanent(errors.New("backup_prune: project mismatch"))
	}
	t, _, err := LoadTarget(ctx, s.Q, s.Open, Net{RootCAs: s.RootCAs, AllowPrivate: s.AllowPrivate}, project)
	if err != nil {
		s.Log.Warn("backup prune skipped", "database_id", dbid, "code", CodeOf(err))
		return nil // nothing to delete with; the next successful backup prunes again
	}
	defer t.Close()
	res, err := Prune(ctx, t.Store, items, DefaultPolicy, func(ctx context.Context, id string, deleted bool) error {
		u, err := uuid.Parse(id)
		if err != nil {
			return err
		}
		bg := context.WithoutCancel(ctx)
		if deleted {
			_, err = s.DB.MarkBackupPruned(bg, u)
		} else {
			_, err = s.DB.SetBackupPruneFailed(bg, u)
		}
		return err
	})
	s.Log.Info("backup prune finished", "database_id", dbid, "pruned", len(res.Pruned), "failed", len(res.Failed), "code", CodeOf(err))
	if err != nil {
		return err
	}
	return nil
}
