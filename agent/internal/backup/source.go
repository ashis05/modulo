package backup

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// The project schedule: one backup per database per day, inside a 3 hour window
// that starts at 20:30 UTC. A stable hash of the database id places
// each database inside the window, so databases do not all start together.
const (
	SlotHour    = 20
	SlotMinute  = 30
	SlotWindow  = 3 * time.Hour
	RetryAfter  = time.Hour // a failed run is retried an hour after it failed
	MaxRetries  = 3         // ... up to three times, then the next day
	projectName = "project"
)

// ProjectSource is the Source for project databases: every ready database whose
// project has an enabled, tested target, once its slot has passed and nothing
// finished since. Sunday's is "weekly", otherwise "daily". Due-ness is read from
// the backups table, so downtime catches up with one backup per database and a
// double tick queues nothing twice (the partial unique index also refuses a
// second open backup for a database).
func (s *Service) ProjectSource() Source {
	return SourceFunc(projectName, s.enqueueProject)
}

// DatabaseSlot is when database id is due on the day whose window starts at the
// most recent 20:30 UTC at or before now: the start plus the id's hashed offset.
// If that moment is still ahead, it is yesterday's slot that counts.
func DatabaseSlot(now time.Time, id string) time.Time {
	slot := LastSlot(now, SlotHour, SlotMinute).Add(SlotOffset(id, SlotWindow))
	if slot.After(now) {
		slot = slot.AddDate(0, 0, -1)
	}
	return slot
}

func (s *Service) enqueueProject(ctx context.Context, now time.Time) (int, error) {
	if s.DB == nil || s.Pool == nil {
		return 0, fail(contracts.BackupErrInternal)
	}
	cands, err := s.DB.ListBackupCandidates(ctx)
	if err != nil {
		return 0, errors.New("list backup candidates failed")
	}
	queued := 0
	for _, c := range cands {
		slot := DatabaseSlot(now, c.ID.String())
		if now.Before(slot) {
			continue
		}
		due, err := s.dueDatabase(ctx, c.ID, now, slot)
		if err != nil {
			return queued, err
		}
		if !due {
			continue
		}
		ok, err := s.queueScheduled(ctx, c, KindFor(slot))
		if err != nil {
			return queued, err
		}
		if ok {
			queued++
		}
	}
	return queued, nil
}

// dueDatabase: nothing open, and either nothing finished since the slot, or only
// failures did and the last one is old enough for a retry (at most MaxRetries).
func (s *Service) dueDatabase(ctx context.Context, id uuid.UUID, now, slot time.Time) (bool, error) {
	rows, err := s.DB.ListScheduledBackupsSince(ctx, db.ListScheduledBackupsSinceParams{DatabaseID: id, Since: slot})
	if err != nil {
		return false, errors.New("list scheduled backups failed")
	}
	var last time.Time
	fails := 0
	for _, r := range rows {
		switch r.Status {
		case string(contracts.BackupQueued), string(contracts.BackupRunning), string(contracts.BackupDone), string(contracts.BackupPruned):
			return false, nil
		case string(contracts.BackupFailed):
			fails++
			if r.FinishedAt != nil && r.FinishedAt.After(last) {
				last = *r.FinishedAt
			}
		}
	}
	if !DueSince(now, slot, last) { // something failed since the slot
		return fails <= MaxRetries && !now.Before(last.Add(RetryAfter)), nil
	}
	return true, nil
}

// queueScheduled inserts the backups row and its job in one transaction.
func (s *Service) queueScheduled(ctx context.Context, c db.ListBackupCandidatesRow, kind contracts.BackupKind) (bool, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return false, errors.New("begin backup queue failed")
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := s.DB.WithTx(tx)
	b, err := q.InsertBackup(ctx, db.InsertBackupParams{
		ProjectID: c.ProjectID, DatabaseID: c.ID, DatabaseSlug: c.Slug, DatabaseKind: c.Kind,
		EngineVersion: pgtype.Text{String: c.Version, Valid: true}, Kind: string(kind),
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return false, nil // one is open already (a manual one, or another tick)
	}
	if err != nil {
		return false, errors.New("insert backup failed")
	}
	payload, _ := json.Marshal(contracts.BackupRunPayload{BackupID: b.ID.String()})
	if _, err := q.InsertJob(ctx, db.InsertJobParams{
		Type: string(contracts.JobBackupRun), Payload: payload, ProjectID: uuid.NullUUID{UUID: c.ProjectID, Valid: true},
	}); err != nil {
		return false, errors.New("insert backup job failed")
	}
	if err := tx.Commit(ctx); err != nil {
		return false, errors.New("commit backup queue failed")
	}
	return true, nil
}
