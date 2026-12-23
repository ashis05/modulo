package backup

import (
	"archive/tar"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"time"

	"filippo.io/age"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// The system backup: Modulo's own state, to the platform admin's bucket,
// encrypted to two age keys. Three objects per run, each streamed (nothing on
// disk):
//
//	<P>system/db/<ts>.sql.gz.age       pg_dump | gzip | age (db recipient)
//	<P>system/keys/<ts>.tar.gz.age     tar(keys/, secrets/) | gzip | age (keys recipient)
//	<P>system/routes/<ts>.tar.gz.age   tar(dynamic/) | gzip | age (db recipient)
//
// This is the layout docs/RECOVERY.md describes. Logs carry codes and sizes only.

// SystemSlotHour and SystemSlotMinute are the daily slot (22:30 UTC).
const (
	SystemSlotHour   = 22
	SystemSlotMinute = 30
)

// SystemKinds are the three objects of a run, in the order they are made.
var SystemKinds = []string{"db", "keys", "routes"}

// systemObjectTimeout bounds one object's stream.
const systemObjectTimeout = 2 * time.Hour

// systemExcludedTables are dumped without their data: ciphertext of project data
// that is short-lived and not worth a bucket's space.
var systemExcludedTables = []string{"db_dump_chunks", "db_results", "obs_results"}

// SystemStore is the part of the database the system backup reads and writes.
type SystemStore interface {
	GetSystemBackupSettings(ctx context.Context) (db.GetSystemBackupSettingsRow, error)
	SetSystemBackupTestResult(ctx context.Context, arg db.SetSystemBackupTestResultParams) (int64, error)
	InsertSystemBackup(ctx context.Context, arg db.InsertSystemBackupParams) (uuid.UUID, error)
	FinishSystemBackupDone(ctx context.Context, arg db.FinishSystemBackupDoneParams) (int64, error)
	FinishSystemBackupFailed(ctx context.Context, arg db.FinishSystemBackupFailedParams) (int64, error)
	FailStaleSystemBackups(ctx context.Context) (int64, error)
	ListScheduledSystemRunsSince(ctx context.Context, since time.Time) ([]db.ListScheduledSystemRunsSinceRow, error)
	ListSystemBackupsDone(ctx context.Context, kind string) ([]db.ListSystemBackupsDoneRow, error)
	MarkSystemBackupPruned(ctx context.Context, id uuid.UUID) (int64, error)
	SetSystemBackupPruneFailed(ctx context.Context, id uuid.UUID) (int64, error)
	InsertJobIfNoneQueued(ctx context.Context, arg db.InsertJobIfNoneQueuedParams) (int64, error)
}

// StreamExecer runs a command in a container and streams its stdout
// (dockerx.Client.ExecStream).
type StreamExecer interface {
	ExecStream(ctx context.Context, name string, cmd []string, env []string, out io.Writer) (int, error)
}

// SystemConfig is where the system backup reads from.
type SystemConfig struct {
	DBContainer string // Modulo's Postgres container
	DBUser      string // the platform database's role (from DATABASE_URL); "" means "modulo"
	DBName      string // the platform database (from DATABASE_URL); "" means "modulo"
	KeysDir     string // the agent's sealing keypair
	SecretsDir  string // the agent's /run/secrets files
	RoutesDir   string // the Traefik dynamic volume
}

// SystemSettings is the loaded system backup configuration: the saved row, both
// parsed recipients and an S3 client with opened credentials. Close it at the
// end of the job.
type SystemSettings struct {
	Row       db.GetSystemBackupSettingsRow
	RecipDB   *age.X25519Recipient
	RecipKeys *age.X25519Recipient
	Store     *Store
}

// Close drops the S3 client and with it the only reference to the credentials.
func (t *SystemSettings) Close() {
	if t != nil {
		t.Store = nil
	}
}

type loadedSystem struct {
	Row   db.GetSystemBackupSettingsRow
	Found bool
}

func (s *Service) net() Net { return Net{RootCAs: s.RootCAs, AllowPrivate: s.AllowPrivate} }

// loadSystem is LoadTarget for the single system row. Fixed codes: not_configured,
// recipient_invalid, credentials_unreadable. After a failure past the lookup the
// row is still returned so the caller can record a result for its revision.
func (s *Service) loadSystem(ctx context.Context) (*SystemSettings, loadedSystem, error) {
	row, err := s.SQ.GetSystemBackupSettings(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, loadedSystem{}, fail(contracts.BackupErrNotConfigured)
	}
	if err != nil {
		return nil, loadedSystem{}, errors.New("load system backup settings failed")
	}
	loaded := loadedSystem{Row: row, Found: true}
	rdb, err := ParseRecipient(row.AgeRecipientDb)
	if err != nil {
		return nil, loaded, err
	}
	rkeys, err := ParseRecipient(row.AgeRecipientKeys)
	if err != nil {
		return nil, loaded, err
	}
	store, err := openStore(s.Open, s.net(), row.Endpoint, row.Region, row.Bucket, row.SealedCredentials, row.KeyID)
	if err != nil {
		return nil, loaded, err
	}
	if s.testStore != nil { // tests only: a plain-http local S3, which the https-only settings row cannot name
		store = s.testStore
	}
	return &SystemSettings{Row: row, RecipDB: rdb, RecipKeys: rkeys, Store: store}, loaded, nil
}

// SystemTest is the system_backup_test job (platform admin only; the queue
// checks that). It proves the same path a run uses, for both recipients.
func (s *Service) SystemTest(ctx context.Context, job db.Job) error {
	ctx, cancel := context.WithTimeout(ctx, testDeadline)
	defer cancel()
	st, loaded, err := s.loadSystem(ctx)
	if err == nil {
		defer st.Close()
		err = s.exercise(ctx, st.Store, st.Row.Prefix+"system/", st.RecipDB)
		if err == nil && st.Row.AgeRecipientKeys != st.Row.AgeRecipientDb {
			err = s.exercise(ctx, st.Store, st.Row.Prefix+"system/", st.RecipKeys)
		}
	}
	code := ""
	if err != nil {
		code = CodeOf(err)
		if code == contracts.BackupErrInternal {
			s.Log.Warn("system backup test failed", "code", code)
		}
	}
	if !loaded.Found {
		return nil
	}
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	n, serr := s.SQ.SetSystemBackupTestResult(context.WithoutCancel(ctx), db.SetSystemBackupTestResultParams{
		ConfigRev: loaded.Row.ConfigRev, TestOk: pgtype.Bool{Bool: err == nil, Valid: true},
		TestErrorCode: pgtype.Text{String: code, Valid: code != ""},
	})
	if serr != nil {
		return errors.New("store system backup test result failed")
	}
	s.Log.Info("system backup test finished", "ok", err == nil, "code", code, "stored", n > 0)
	return nil
}

// SystemTimestamp is the <ts> of an object key: UTC, YYYYMMDDTHHMMSSZ.
func SystemTimestamp(t time.Time) string { return t.UTC().Format("20060102T150405Z") }

// SystemObjectKey builds the key of one object of a run.
func SystemObjectKey(prefix, kind string, ts time.Time) string {
	switch kind {
	case "db":
		return prefix + "system/db/" + SystemTimestamp(ts) + ".sql.gz.age"
	case "keys":
		return prefix + "system/keys/" + SystemTimestamp(ts) + ".tar.gz.age"
	default:
		return prefix + "system/routes/" + SystemTimestamp(ts) + ".tar.gz.age"
	}
}

// SystemRun is the system_backup_run job: a scheduled run (no requester: daily,
// or weekly on Sunday) or "Run now" (a requester: manual). It holds the global
// backup gate, then makes the three objects one after the other; one failing
// does not stop the others. The job ends cleanly whatever the outcome (the
// result is in system_backups); only a cancelled agent returns an error, so the
// queue retries it.
func (s *Service) SystemRun(ctx context.Context, job db.Job) error {
	manual := job.RequestedBy.Valid
	st, _, err := s.loadSystem(ctx)
	if err != nil {
		if manual {
			s.recordRefused(ctx, job, CodeOf(err))
		}
		return nil
	}
	defer st.Close()
	// A scheduled run only happens for a settings row that is enabled and whose
	// last test passed (the panel and the schedule check it too).
	if !manual && (!st.Row.Enabled || !st.Row.TestOk.Valid || !st.Row.TestOk.Bool) {
		return nil
	}

	release, err := RunGate.AcquireWithin(ctx, BusyWait)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if manual {
			s.recordRefused(ctx, job, CodeOf(err))
		}
		return nil // scheduled: nothing recorded, so the next tick tries again
	}
	defer release()
	// The gate is held, so no system run is really in progress: a "running" row is a crash.
	if _, err := s.SQ.FailStaleSystemBackups(ctx); err != nil {
		return errors.New("close stale system backups failed")
	}

	now := s.now()
	sched := string(contracts.BackupManual)
	if !manual {
		sched = string(KindFor(now))
	}
	runID := uuid.New()
	var rb uuid.NullUUID
	if manual {
		rb = job.RequestedBy
	}
	for _, kind := range SystemKinds {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rec, fp := st.RecipDB, st.Row.FingerprintDb
		if kind == "keys" {
			rec, fp = st.RecipKeys, st.Row.FingerprintKeys
		}
		id, err := s.SQ.InsertSystemBackup(ctx, db.InsertSystemBackupParams{
			Kind: kind, ScheduleKind: sched, RunID: runID, RequestedBy: rb})
		if err != nil {
			return errors.New("record system backup failed")
		}
		key := SystemObjectKey(st.Row.Prefix, kind, now)
		octx, cancel := context.WithTimeout(ctx, systemObjectTimeout)
		res, serr := Stream(octx, st.Store, StreamOptions{
			Key: key, Recipient: rec, Gzip: true,
			Meta: map[string]string{"modulo-kind": "system-" + kind, "modulo-recipient": fp},
			Log:  s.Log.With("system_backup", kind),
		}, s.systemProducer(kind))
		cancel()
		bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if serr != nil {
			code := CodeOf(serr)
			s.Log.Warn("system backup object failed", "kind", kind, "code", code)
			if _, ferr := s.SQ.FinishSystemBackupFailed(bg, db.FinishSystemBackupFailedParams{
				ID: id, ErrorCode: pgtype.Text{String: code, Valid: true}}); ferr != nil {
				stop()
				return errors.New("record system backup result failed")
			}
			stop()
			continue
		}
		sum, _ := hex.DecodeString(res.SHA256)
		_, ferr := s.SQ.FinishSystemBackupDone(bg, db.FinishSystemBackupDoneParams{
			ID: id, ObjectKey: pgtype.Text{String: key, Valid: true},
			SizeBytes: pgtype.Int8{Int64: res.CipherBytes, Valid: true}, Sha256: sum,
			RecipientFingerprint: pgtype.Text{String: fp, Valid: true},
		})
		if ferr != nil {
			stop()
			// The object exists but its row does not say so: delete it rather than leave an orphan.
			_ = st.Store.Delete(bg, key)
			return errors.New("record system backup result failed")
		}
		s.Log.Info("system backup object stored", "kind", kind, "cipher_bytes", res.CipherBytes)
		if perr := s.pruneSystem(bg, st.Store, kind); perr != nil {
			s.Log.Warn("system backup prune failed", "kind", kind, "code", CodeOf(perr))
		}
		stop()
	}
	return nil
}

// recordRefused records a manual run that could not start, as one failed row per
// object with the code, so "Run now" shows why. Best effort.
func (s *Service) recordRefused(ctx context.Context, job db.Job, code string) {
	if !job.RequestedBy.Valid {
		return
	}
	bg, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer stop()
	runID := uuid.New()
	for _, kind := range SystemKinds {
		id, err := s.SQ.InsertSystemBackup(bg, db.InsertSystemBackupParams{
			Kind: kind, ScheduleKind: string(contracts.BackupManual), RunID: runID, RequestedBy: job.RequestedBy})
		if err != nil {
			return
		}
		_, _ = s.SQ.FinishSystemBackupFailed(bg, db.FinishSystemBackupFailedParams{
			ID: id, ErrorCode: pgtype.Text{String: code, Valid: true}})
	}
}

// pruneSystem applies retention to one series (one object kind): 7 daily, 4
// weekly (and the default of 3 manual). It deletes only keys that are in done rows.
func (s *Service) pruneSystem(ctx context.Context, store Deleter, kind string) error {
	rows, err := s.SQ.ListSystemBackupsDone(ctx, kind)
	if err != nil {
		return fail(contracts.BackupErrInternal)
	}
	items := make([]Item, 0, len(rows))
	for _, r := range rows {
		if !r.ObjectKey.Valid {
			continue
		}
		items = append(items, Item{ID: r.ID.String(), Key: r.ObjectKey.String, Time: r.CreatedAt, Kind: r.ScheduleKind})
	}
	_, err = Prune(ctx, store, items, DefaultPolicy, func(ctx context.Context, id string, deleted bool) error {
		u, perr := uuid.Parse(id)
		if perr != nil {
			return perr
		}
		if deleted {
			_, e := s.SQ.MarkSystemBackupPruned(ctx, u)
			return e
		}
		_, e := s.SQ.SetSystemBackupPruneFailed(ctx, u)
		return e
	})
	return err
}

// systemProducer is the plaintext source of one object.
func (s *Service) systemProducer(kind string) Producer {
	switch kind {
	case "db":
		return s.dumpProducer()
	case "keys":
		return TarProducer(TarDir{Name: "keys", Path: s.Sys.KeysDir, Required: true}, TarDir{Name: "secrets", Path: s.Sys.SecretsDir})
	default:
		return TarProducer(TarDir{Name: "dynamic", Path: s.Sys.RoutesDir})
	}
}

// dumpProducer runs pg_dump inside Modulo's own db container, over its unix
// socket (like dbmgr.AdminExec), and streams the SQL out. Plain format, so a
// restore is `gunzip | psql`. The three excluded tables keep their definition.
func (s *Service) dumpProducer() Producer {
	return func(ctx context.Context, w io.Writer) error {
		ex := s.Exec
		if ex == nil {
			return fail(contracts.BackupErrDumpFailed)
		}
		user, name := s.Sys.DBUser, s.Sys.DBName
		if user == "" {
			user = "modulo"
		}
		if name == "" {
			name = "modulo"
		}
		cmd := []string{"pg_dump", "-h", "/var/run/postgresql", "-U", user, "-d", name, "-w", "--format=plain"}
		for _, t := range systemExcludedTables {
			cmd = append(cmd, "--exclude-table-data=public."+t)
		}
		code, err := ex.ExecStream(ctx, s.Sys.DBContainer, cmd, nil, w)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isSinkErr(err) {
				return err // the upload side failed: Stream reports that, not a failed dump
			}
			return fail(contracts.BackupErrDumpFailed)
		}
		if code != 0 {
			return fail(contracts.BackupErrDumpFailed)
		}
		return nil
	}
}

// isSinkErr matches dockerx.ErrExecSink without importing it here (the backup
// package keeps its Docker dependency to the one interface above).
func isSinkErr(err error) bool {
	return err != nil && err.Error() == "exec stream: the output writer failed"
}

// TarDir is one top-level folder of a tar bundle: the files under Path are
// stored as Name/<relative path>.
type TarDir struct {
	Name     string
	Path     string
	Required bool // fail when the folder holds no file at all
}

// TarProducer writes a tar of regular files from the given folders. Symlinks and
// special files are skipped. Nothing is written to disk and file contents are
// never logged. A file that changes size while it is read ends the run.
func TarProducer(dirs ...TarDir) Producer {
	return func(ctx context.Context, w io.Writer) error {
		tw := tar.NewWriter(w)
		for _, d := range dirs {
			n, err := tarOneDir(ctx, tw, d)
			if err != nil {
				return err
			}
			if n == 0 && d.Required {
				return fail(contracts.BackupErrDumpFailed)
			}
		}
		if err := tw.Close(); err != nil {
			return err
		}
		return nil
	}
}

func tarOneDir(ctx context.Context, tw *tar.Writer, d TarDir) (int, error) {
	root := d.Path
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return 0, fail(contracts.BackupErrDumpFailed)
	}
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: d.Name + "/", Mode: 0o700}); err != nil {
		return 0, err
	}
	fsys := os.DirFS(root)
	count := 0
	err := fs.WalkDir(fsys, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return fail(contracts.BackupErrDumpFailed)
		}
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if p == "." {
			return nil
		}
		name := path.Join(d.Name, p)
		info, ierr := e.Info()
		if ierr != nil {
			return fail(contracts.BackupErrDumpFailed)
		}
		switch {
		case e.IsDir():
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name + "/", Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()})
		case info.Mode().IsRegular():
		default:
			return nil
		}
		f, oerr := fsys.Open(p)
		if oerr != nil {
			return fail(contracts.BackupErrDumpFailed)
		}
		defer f.Close()
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Size: info.Size(),
			Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()}); err != nil {
			return err
		}
		n, cerr := io.Copy(tw, io.LimitReader(ctxReader{ctx: ctx, r: f}, info.Size()))
		if cerr != nil {
			return cerr
		}
		if n != info.Size() {
			return fail(contracts.BackupErrDumpFailed)
		}
		count++
		return nil
	})
	return count, err
}

// SystemSource is the schedule Source for the daily system backup: due when the
// 22:30 UTC slot has passed and no scheduled run was started or finished since
// it; a run whose objects did not all succeed is retried an hour after it
// ended, up to MaxAttempts runs a slot (RetryDue). It queues one system_backup_run job (no requester) unless one is waiting.
// Nothing is queued unless the settings are enabled and their last test passed.
func (s *Service) SystemSource() Source {
	return SourceFunc("system_backup", func(ctx context.Context, now time.Time) (int, error) {
		row, err := s.SQ.GetSystemBackupSettings(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, errors.New("read system backup settings failed")
		}
		if !row.Enabled || !row.TestOk.Valid || !row.TestOk.Bool {
			return 0, nil
		}
		slot := LastSlot(now, SystemSlotHour, SystemSlotMinute)
		runs, err := s.SQ.ListScheduledSystemRunsSince(ctx, slot)
		if err != nil {
			return 0, errors.New("read last system backup failed")
		}
		// A run is one attempt; it failed if any of its db/keys/routes objects
		// failed, and a failed run is retried whole (the objects are cheap to
		// remake and each retry is its own run id).
		attempts := make([]Attempt, 0, len(runs))
		for _, r := range runs {
			attempts = append(attempts, Attempt{At: r.LastAt, Running: r.Running, Failed: r.Failed})
		}
		if !RetryDue(now, slot, attempts) {
			return 0, nil
		}
		payload, _ := json.Marshal(contracts.SystemBackupPayload{})
		_, err = s.SQ.InsertJobIfNoneQueued(ctx, db.InsertJobIfNoneQueuedParams{
			Type: string(contracts.JobSystemBackupRun), Payload: payload})
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil // one is queued already
		}
		if err != nil {
			return 0, errors.New("queue system backup failed")
		}
		return 1, nil
	})
}
