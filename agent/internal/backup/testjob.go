package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"time"

	"filippo.io/age"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// testObjectDir is the folder, under the project's prefix, where the connection
// test writes. Its name starts with a dot so it never looks like a backup.
const testObjectDir = ".modulo-test/"

// testDeadline bounds one connection test.
const testDeadline = 90 * time.Second

// TestStore is what the test job needs from the database.
type TestStore interface {
	TargetStore
	SetBackupTestResult(ctx context.Context, arg db.SetBackupTestResultParams) (int64, error)
}

// Service holds what the backup jobs share.
type Service struct {
	Q    TestStore
	Open Opener
	Log  *slog.Logger
	// RootCAs trusts extra CAs for the S3 endpoint. Tests only.
	RootCAs *x509.CertPool
	// AllowPrivate lets the S3 client reach loopback addresses. Tests only.
	AllowPrivate bool
	// Schedule is the backup_schedule tick. The system backup and the project
	// backups register their "what is due" Source on it.
	Schedule *Schedule
	// SQ and Sys are the system backup's.
	SQ  SystemStore
	Sys SystemConfig
	// Exec streams a command's stdout out of a container (the system backup's pg_dump); New fills it from the Docker client.
	Exec StreamExecer

	// moveStore and mover replace the S3 client and the transaction of backup_prefix_move. Tests only.
	moveStore moveStore
	mover     moveDB

	testStore *Store // tests only (system backup): replaces the S3 client built from the settings

	// The project backup jobs (backup_run, backup_prune and the project schedule
	// source). DB and Pool are the real database; tests that only run
	// backup_test leave them nil.
	DB     *db.Queries
	Pool   *pgxpool.Pool
	Docker dockerx.Docker
	// MaxBytes caps one backup's ciphertext (BACKUP_MAX_BYTES; 0 is the default 20 GiB).
	MaxBytes int64
	// DumpDeadline bounds the dump helper (0 is DumpDeadline). BusyWait is how
	// long a run waits for RunGate (0 is BusyWait). Tests shorten both.
	DumpDeadline time.Duration
	BusyWait     time.Duration
	// Now is the clock for object names and the schedule (nil is time.Now).
	Now func() time.Time
	// ApplyDeadline bounds the restore's psql helper, ScratchWait how long a restore
	// waits for its new database and ReadyPoll how often it looks (0 is the
	// default for each). Tests shorten them.
	ApplyDeadline time.Duration
	ScratchWait   time.Duration
	ReadyPoll     time.Duration
	// Scratch removes the empty scratch database of a failed restore. Nil
	// means a failed restore leaves it for the user and does not retry.
	Scratch ScratchRemover
	// RetryBackoff is the wait before a restore's second attempt (the third waits
	// twice as long); 0 is RestoreBackoff. Tests shorten it.
	RetryBackoff time.Duration
	// applyFault, set only by tests, fails the apply step of an attempt with a
	// fixed code before psql runs ("" lets it run).
	applyFault func(attempt int) string
}

// Test is the backup_test job. It loads the project's target, then proves the
// whole path a backup uses: it writes a 1 KiB random object, age-encrypted to the
// saved recipient (so the recipient is proved to parse), lists the folder, reads
// the object back and deletes it. The result (ok or a fixed code) is stored for
// the settings revision it ran against, so a slow test of old settings can never
// mark new ones as tested. The job itself always ends cleanly: a failed test is a
// result, not a retry. Its role check (backup.manage) is the queue's.
func (s *Service) Test(ctx context.Context, job db.Job) error {
	var p contracts.BackupTestPayload
	if json.Unmarshal(job.Payload, &p) != nil {
		return queue.Permanent(errors.New("backup_test: bad payload"))
	}
	pid, err := uuid.Parse(p.ProjectID)
	if err != nil || !job.ProjectID.Valid || job.ProjectID.UUID != pid {
		// The payload and the job must name the same project, or the role that
		// was checked was for another project's target.
		return queue.Permanent(errors.New("backup_test: project mismatch"))
	}
	ctx, cancel := context.WithTimeout(ctx, testDeadline)
	defer cancel()

	t, loaded, err := LoadTarget(ctx, s.Q, s.Open, Net{RootCAs: s.RootCAs, AllowPrivate: s.AllowPrivate}, pid)
	if err == nil {
		defer t.Close()
		err = s.exercise(ctx, t.Store, t.Row.Prefix, t.Recipient)
	}
	code := ""
	if err != nil {
		code = CodeOf(err)
		if code == contracts.BackupErrInternal {
			s.Log.Warn("backup test failed", "project_id", pid, "code", code)
		}
	}
	if !loaded.Found {
		return nil // no target: nothing to record
	}
	// A cancelled agent (shutdown) leaves no result; the job is retried.
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	n, serr := s.Q.SetBackupTestResult(context.WithoutCancel(ctx), db.SetBackupTestResultParams{
		ProjectID: pid, ConfigRev: loaded.Row.ConfigRev, TestOk: pgtype.Bool{Bool: err == nil, Valid: true},
		TestErrorCode: pgtype.Text{String: code, Valid: code != ""},
	})
	if serr != nil {
		return errors.New("store backup test result failed")
	}
	s.Log.Info("backup test finished", "project_id", pid, "ok", err == nil, "code", code, "stored", n > 0)
	return nil
}

// exercise is the round trip. The object name is random, so a repeat of the job
// (or two at once) never collides.
func (s *Service) exercise(ctx context.Context, store *Store, prefix string, rec age.Recipient) error {
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fail(contracts.BackupErrInternal)
	}
	key := prefix + testObjectDir + hex.EncodeToString(rnd[:])
	plain := make([]byte, 1024)
	if _, err := rand.Read(plain); err != nil {
		return fail(contracts.BackupErrInternal)
	}
	var enc bytes.Buffer
	w, err := EncryptTo(&enc, rec)
	if err != nil {
		return err
	}
	if _, err := w.Write(plain); err != nil {
		return fail(contracts.BackupErrInternal)
	}
	if err := w.Close(); err != nil {
		return fail(contracts.BackupErrInternal)
	}
	want := enc.Len()

	// Whatever happens next, try to leave nothing behind.
	defer func() {
		bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer stop()
		_ = store.Delete(bg, key)
	}()

	if err := store.BucketExists(ctx); err != nil {
		return err
	}
	if _, err := store.Put(ctx, key, bytes.NewReader(enc.Bytes()), map[string]string{"modulo-test": "1"}); err != nil {
		return err
	}
	keys, err := store.List(ctx, prefix+testObjectDir, 100)
	if err != nil {
		return err
	}
	found := false
	for _, k := range keys {
		found = found || k == key
	}
	if !found {
		return fail(contracts.BackupErrUploadFailed)
	}
	rc, err := store.Get(ctx, key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return fail(contracts.BackupErrUploadFailed)
		}
		return err
	}
	defer rc.Close()
	got, err := io.ReadAll(io.LimitReader(rc, int64(want)+1))
	if err != nil {
		return mapErr(ctx, err, contracts.BackupErrInternal)
	}
	if !bytes.Equal(got, enc.Bytes()) {
		return fail(contracts.BackupErrUploadFailed)
	}
	return store.Delete(ctx, key)
}
