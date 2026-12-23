package backup

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Run is the backup_run job: one database of one project, to the project's own
// bucket. The row in `backups` is the contract. It is claimed queued to running
// (a crashed or repeated job never runs it twice), every failure after the claim
// ends the row `failed` with a fixed code, and a success records the object key,
// the ciphertext size and sha256 and the recipient fingerprint. The role was
// checked by the queue (backup.manage) and is checked again here. The
// run holds RunGate for its whole length, so one backup runs at a time.
func (s *Service) Run(ctx context.Context, job db.Job) error {
	var p contracts.BackupRunPayload
	if json.Unmarshal(job.Payload, &p) != nil {
		return queue.Permanent(errors.New("backup_run: bad payload"))
	}
	id, err := uuid.Parse(p.BackupID)
	if err != nil {
		return queue.Permanent(errors.New("backup_run: bad backup id"))
	}
	_, err = s.runBackup(ctx, job, id)
	return err
}

// runBackup is the body of Run for one backups row. It returns the fixed code
// the row ended with ("" when it is done, or when the row was not runnable and
// nothing ran) and an error only when the queue should retry or stop the job.
func (s *Service) runBackup(ctx context.Context, job db.Job, id uuid.UUID) (string, error) {
	row, err := s.DB.StartBackup(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", s.notStarted(ctx, id)
	}
	if err != nil {
		return "", errors.New("claim backup failed") // nothing ran: the queue may retry
	}

	started := s.now()
	res, code := s.run(ctx, job, row, started)
	bg := context.WithoutCancel(ctx)
	if code != "" {
		if errors.Is(ctx.Err(), context.Canceled) {
			code = contracts.BackupErrInterrupted // the agent is stopping
		}
		if _, err := s.DB.FinishBackupFailed(bg, db.FinishBackupFailedParams{ID: id, ErrorCode: pgtype.Text{String: code, Valid: true}}); err != nil {
			s.Log.Error("backup failure could not be recorded", "backup_id", id)
			return code, queue.Permanent(errors.New("backup outcome could not be recorded"))
		}
		s.audit(bg, job, row, "backup.failed", map[string]any{"backup_id": id.String(), "code": code})
		s.Log.Info("backup failed", "backup_id", id, "database_id", row.DatabaseID, "kind", row.Kind, "code", code)
		return code, nil
	}
	n, err := s.DB.FinishBackupDone(bg, db.FinishBackupDoneParams{
		ID: id, ObjectKey: pgtype.Text{String: res.key, Valid: true}, SizeBytes: pgtype.Int8{Int64: res.CipherBytes, Valid: true},
		Sha256: res.sum, RecipientFingerprint: pgtype.Text{String: res.fp, Valid: true},
	})
	if err != nil || n == 0 {
		// The row left "running" (reaped, or the project went) while the object was stored: do not orphan it.
		s.removeObject(bg, res)
		s.Log.Error("backup could not be marked done", "backup_id", id)
		return contracts.BackupErrInternal, queue.Permanent(errors.New("backup outcome could not be recorded"))
	}
	s.audit(bg, job, row, "backup.done", map[string]any{"backup_id": id.String(), "bytes": res.CipherBytes})
	s.Log.Info("backup done", "backup_id", id, "database_id", row.DatabaseID, "kind", row.Kind,
		"cipher_bytes", res.CipherBytes, "src_bytes", res.SrcBytes)
	s.queuePrune(bg, row)
	return "", nil
}

// notStarted handles a backup that is not queued: running means a crashed attempt
// (fail it, never rerun it), anything else is already finished.
func (s *Service) notStarted(ctx context.Context, id uuid.UUID) error {
	b, err := s.DB.GetBackup(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.New("read backup failed")
	}
	if b.Status != string(contracts.BackupRunning) {
		return nil
	}
	if _, err := s.DB.FinishBackupFailed(ctx, db.FinishBackupFailedParams{ID: id, ErrorCode: pgtype.Text{String: contracts.BackupErrInterrupted, Valid: true}}); err != nil {
		return errors.New("fail interrupted backup failed")
	}
	s.Log.Warn("backup was interrupted, not run again", "backup_id", id)
	return nil
}

type runResult struct {
	StreamResult
	key string
	sum []byte
	fp  string
	t   *Target
}

func (s *Service) removeObject(ctx context.Context, r runResult) {
	if r.t == nil || r.t.Store == nil {
		return
	}
	dctx, stop := context.WithTimeout(ctx, 20*time.Second)
	defer stop()
	_ = r.t.Store.Delete(dctx, r.key)
}

// run does everything between the claim and the result. It returns a fixed code,
// "" for success.
func (s *Service) run(ctx context.Context, job db.Job, b db.Backup, started time.Time) (runResult, string) {
	var zero runResult
	// Checks that need no secret.
	if !job.ProjectID.Valid || job.ProjectID.UUID != b.ProjectID {
		return zero, contracts.DbErrForbidden
	}
	if !s.requesterOK(ctx, job, b) {
		return zero, contracts.DbErrForbidden
	}
	d, err := s.DB.GetDatabase(ctx, b.DatabaseID)
	if err != nil || d.ProjectID != b.ProjectID || d.Kind != b.DatabaseKind {
		return zero, contracts.BackupErrDbUnavailable
	}
	// A final backup runs while the delete job has the row 'deleting'.
	okStatus := d.Status == string(contracts.DatabaseReady) ||
		(b.Kind == string(contracts.BackupFinal) && d.Status == string(contracts.DatabaseDeleting))
	if !okStatus || !d.ImageRef.Valid || d.ImageRef.String == "" {
		return zero, contracts.BackupErrDbUnavailable
	}
	img, err := dbmgr.ImageFor(d.Kind, d.Version)
	if err != nil || s.Docker == nil {
		return zero, contracts.BackupErrNotConfigured
	}
	t, _, err := LoadTarget(ctx, s.Q, s.Open, Net{RootCAs: s.RootCAs, AllowPrivate: s.AllowPrivate}, b.ProjectID)
	if err != nil {
		return zero, CodeOf(err)
	}
	defer t.Close()
	if !t.Row.Enabled {
		return zero, contracts.BackupErrNotConfigured
	}
	if !t.Row.TestOk.Valid || !t.Row.TestOk.Bool {
		return zero, contracts.BackupErrTargetUntested
	}
	slug, err := s.DB.GetProjectSlug(ctx, b.ProjectID)
	if err != nil {
		return zero, contracts.BackupErrInternal
	}
	// The password for the login the dump uses: Postgres `app`, Redis
	// modulo_admin.
	sealed := d.SealedPassword
	if d.Kind == string(contracts.DatabaseRedis) {
		sealed = d.SealedAdminPassword
	}
	if len(sealed) == 0 || !d.KeyID.Valid {
		return zero, contracts.BackupErrDbUnavailable
	}
	pw, err := s.Open(sealed, d.KeyID.String)
	if err != nil {
		return zero, contracts.BackupErrDbUnavailable
	}
	suffix := "sql.gz.age"
	if d.Kind == string(contracts.DatabaseRedis) {
		suffix = "rdb.age"
	}
	bid := strings.ReplaceAll(b.ID.String(), "-", "")
	key := fmt.Sprintf("%s%s/%s/%s/%s-%s.%s", t.Row.Prefix, slug, d.Slug, b.Kind, started.UTC().Format("20060102T150405Z"), bid[24:], suffix)
	producer, err := DumpProducer(s.Docker, DumpSpec{
		Name: "modulo-bk-" + bid[:20], Kind: d.Kind, Image: d.ImageRef.String, User: img.User,
		Network: dockerx.NetworkName(b.ProjectID.String()), Host: d.Slug, Password: pw.Value(), RolePrefix: d.RolePrefix, Deadline: s.DumpDeadline,
	})
	if err != nil {
		return zero, CodeOf(err)
	}

	// One backup at a time, platform-wide.
	wait := s.BusyWait
	if wait <= 0 {
		wait = BusyWait
	}
	release, err := RunGate.AcquireWithin(ctx, wait)
	if err != nil {
		return zero, CodeOf(err)
	}
	defer release()

	fp := Fingerprint(t.Row.AgeRecipient)
	sr, err := Stream(ctx, t.Store, StreamOptions{
		Key: key, Recipient: t.Recipient, MaxBytes: s.MaxBytes, Log: s.Log,
		Meta: map[string]string{"modulo-db": d.Slug, "modulo-kind": b.Kind, "modulo-engine": d.Kind + d.Version, "modulo-recipient-fp": fp},
	}, producer)
	if err != nil {
		return zero, CodeOf(err)
	}
	sum, err := hex.DecodeString(sr.SHA256)
	if err != nil || len(sum) != 32 {
		_ = t.Store.Delete(context.WithoutCancel(ctx), key)
		return zero, contracts.BackupErrInternal
	}
	return runResult{StreamResult: sr, key: key, sum: sum, fp: fp, t: t}, ""
}

// requesterOK is the role re-check. A job with a requester must come from the
// person the backups row names, who must still be allowed in and still hold
// backup.manage; a job without one (the schedule) only runs a row nobody
// requested, and never a manual one.
func (s *Service) requesterOK(ctx context.Context, job db.Job, b db.Backup) bool {
	if !job.RequestedBy.Valid {
		return !b.RequestedBy.Valid && b.Kind != string(contracts.BackupManual)
	}
	if !b.RequestedBy.Valid || b.RequestedBy.UUID != job.RequestedBy.UUID {
		return false
	}
	uid := job.RequestedBy.UUID
	if access, err := authz.CheckSignIn(ctx, s.DB, uid); err != nil || access != authz.AccessAllowed {
		return false
	}
	isAdmin, err := s.DB.IsPlatformAdmin(ctx, uid)
	if err != nil {
		return false
	}
	role := ""
	if r, err := s.DB.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: b.ProjectID, UserID: uid}); err == nil {
		role = r.Role
	}
	// A final backup is part of a database delete: its requester holds database.delete.
	action := "backup.manage"
	if b.Kind == string(contracts.BackupFinal) {
		action = "database.delete"
	}
	return authz.Allowed(role, isAdmin, action)
}

// queuePrune asks for the retention pass of this database. One waiting or
// running prune per database is enough.
func (s *Service) queuePrune(ctx context.Context, b db.Backup) {
	payload, _ := json.Marshal(contracts.BackupPrunePayload{DatabaseID: b.DatabaseID.String()})
	_, err := s.DB.InsertJobForDatabaseIfNone(ctx, db.InsertJobForDatabaseIfNoneParams{
		Type: string(contracts.JobBackupPrune), Payload: payload, ProjectID: uuid.NullUUID{UUID: b.ProjectID, Valid: true},
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.Log.Warn("backup prune could not be queued", "database_id", b.DatabaseID)
	}
}

// audit records a finished backup: ids, sizes and fixed codes, never content.
func (s *Service) audit(ctx context.Context, job db.Job, b db.Backup, action string, meta map[string]any) {
	m, _ := json.Marshal(meta)
	err := s.DB.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: job.ProjectID, Action: action,
		Target: pgtype.Text{String: b.DatabaseID.String(), Valid: true}, Metadata: m,
	})
	if err != nil {
		s.Log.Warn("backup audit failed", "backup_id", b.ID)
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
