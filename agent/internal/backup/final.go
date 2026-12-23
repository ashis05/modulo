package backup

import (
	"context"
	"errors"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// FinalApplies reports whether a delete of d must take a final backup first: the
// project has an enabled target whose last test passed and, for Redis, that opted
// in with include_redis. The panel asks the same question (finalBackupFor) to
// tell the user; the agent decides again here and never trusts the panel.
func (s *Service) FinalApplies(ctx context.Context, d db.Database) (bool, error) {
	if s.DB == nil {
		return false, nil
	}
	t, err := s.DB.GetBackupTarget(ctx, d.ProjectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errors.New("read backup target failed")
	}
	if !t.Enabled || !t.TestOk.Valid || !t.TestOk.Bool {
		return false, nil
	}
	if d.Kind == string(contracts.DatabaseRedis) && !t.IncludeRedis {
		return false, nil
	}
	return true, nil
}

// TakeFinal makes the final backup of d for the database_delete job and waits for
// it. It returns the backups row id and "" on success, or a fixed code when the
// backup failed (the delete must then stop). An error means "nothing was decided,
// retry the job". The row is kind 'final', requested by the job's requester, and
// runs through the same pipeline as every backup (RunGate and all).
//
// A retry reuses a final backup that finished in the last 24 hours (the delete
// failed after it), takes over a queued one this job left behind, and never
// touches somebody else's open backup: it asks the queue to retry later instead.
func (s *Service) TakeFinal(ctx context.Context, job db.Job, d db.Database) (uuid.UUID, string, error) {
	if s.DB == nil {
		return uuid.Nil, "", errors.New("backup service has no database")
	}
	if done, err := s.DB.GetRecentFinalBackup(ctx, d.ID); err == nil {
		return done.ID, "", nil
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", errors.New("read final backups failed")
	}
	var id uuid.UUID
	open, err := s.DB.GetOpenBackupForDatabase(ctx, d.ID)
	switch {
	case err == nil && open.Kind == string(contracts.BackupFinal) && open.Status == string(contracts.BackupQueued):
		id = open.ID
	case err == nil && open.Kind == string(contracts.BackupFinal) && open.Status == string(contracts.BackupRunning):
		// A crashed attempt of this very delete: end it and start a fresh one.
		if _, err := s.DB.FinishBackupFailed(ctx, db.FinishBackupFailedParams{ID: open.ID, ErrorCode: pgtype.Text{String: contracts.BackupErrInterrupted, Valid: true}}); err != nil {
			return uuid.Nil, "", errors.New("end interrupted final backup failed")
		}
	case err == nil:
		return uuid.Nil, "", errors.New("another backup of this database is running; the delete waits")
	case !errors.Is(err, pgx.ErrNoRows):
		return uuid.Nil, "", errors.New("read open backups failed")
	}
	if id == uuid.Nil {
		b, err := s.DB.InsertBackup(ctx, db.InsertBackupParams{
			ProjectID: d.ProjectID, DatabaseID: d.ID, DatabaseSlug: d.Slug, DatabaseKind: d.Kind,
			EngineVersion: pgtype.Text{String: d.Version, Valid: d.Version != ""},
			Kind:          string(contracts.BackupFinal), RequestedBy: job.RequestedBy,
		})
		if err != nil {
			return uuid.Nil, "", fmt.Errorf("insert final backup failed")
		}
		id = b.ID
	}
	code, err := s.runBackup(ctx, job, id)
	if err == nil && code == contracts.BackupErrBusy {
		// The global gate stayed taken (another backup is still running): the
		// target is fine, so this is not a reason to block the delete. The row
		// stays "deleting" and the queue retries the job later.
		return id, "", errors.New("another backup is still running; the delete waits")
	}
	return id, code, err
}
