package backup

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

// ApplyDeadline bounds the psql helper of one restore.
const ApplyDeadline = 4 * time.Hour

// ScratchWait is how long a restore waits for its new database to come up.
const ScratchWait = 5 * time.Minute

// RestoreBackoff is the wait before the second attempt of a restore; the third
// waits twice as long.
const RestoreBackoff = 3 * time.Second

// cleanupWait bounds the removal of a scratch database after a failed attempt.
const cleanupWait = 10 * time.Minute

// ScratchRemover deletes the scratch database a restore made (dbmgr.Service).
// It must refuse any database that is not exactly the one named by id, project
// and slug.
type ScratchRemover interface {
	RemoveRestoreScratch(ctx context.Context, id, projectID uuid.UUID, slug string, actor uuid.NullUUID) error
}

// exitRestore is what the restore script exits with when psql refuses the dump
// (a bad statement, a failed COPY). It is one transaction, so nothing was applied.
const exitRestore = 43

// restoreScript runs as `sh -c script sh <host>`. The first stdin line is the
// scratch database's own `app` password (never env or argv); the rest of stdin
// is the SQL. --single-transaction with ON_ERROR_STOP means any failure rolls
// everything back. psql's stdout goes nowhere and its stderr stays in the
// helper's memory-backed /tmp, searched and never copied out (it can echo data).
const restoreScript = `IFS= read -r PGPASSWORD || exit 2
export PGPASSWORD PGCONNECT_TIMEOUT=10 PGOPTIONS='-c statement_timeout=0 -c lock_timeout=0 -c idle_in_transaction_session_timeout=0'
psql -X -q -h "$1" -p 5432 -U app -d app --single-transaction -v ON_ERROR_STOP=1 -f - >/dev/null 2>/tmp/e
rc=$?
[ "$rc" -eq 0 ] && exit 0
grep -qE 'could not translate host|Connection refused|could not connect|connection to server|password authentication failed|the database system is' /tmp/e && exit 41
exit 43`

// Restore is the backup_restore job: restore one backup into a NEW scratch
// database, with a private key the user pasted in the browser.
//
// The key arrives sealed to the agent in restore_requests.sealed_input;
// ClaimRestoreRequest hands it over and nulls the column in one statement, and
// every later path (success, failure, a crash) leaves it null. It lives in this
// function's memory only, is never logged, audited or returned, and is wiped at
// the end. Two passes over the object: pass 1 proves the file is intact and the
// key is the right one, and only then is anything created or applied (a wrong key
// or a damaged file leaves no scratch database behind). Pass 2 streams it into
// psql in one transaction. Only a fixed code is ever recorded.
func (s *Service) Restore(ctx context.Context, job db.Job) error {
	var p contracts.BackupRestorePayload
	if json.Unmarshal(job.Payload, &p) != nil {
		return queue.Permanent(errors.New("backup_restore: bad payload"))
	}
	id, err := uuid.Parse(p.RestoreID)
	if err != nil {
		return queue.Permanent(errors.New("backup_restore: bad restore id"))
	}
	_, _ = s.DB.SweepRestoreInputs(ctx) // a key nobody opened does not wait around
	claimed, err := s.DB.ClaimRestoreRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return s.restoreNotStarted(ctx, job, id)
	}
	if err != nil {
		return errors.New("claim restore failed") // nothing ran: the queue may retry
	}
	sealed := claimed.SealedInput
	defer func() { clear(sealed) }()

	code := s.restore(ctx, job, claimed, sealed)
	bg := context.WithoutCancel(ctx)
	status := "done"
	if code != "" {
		status = "failed"
		if errors.Is(ctx.Err(), context.Canceled) {
			code = contracts.BackupErrInterrupted // the agent is stopping
		}
	}
	n, err := s.DB.FinishRestoreRequest(bg, db.FinishRestoreRequestParams{
		ID: id, Status: status, ErrorCode: pgtype.Text{String: code, Valid: code != ""},
	})
	if err != nil || n == 0 {
		s.Log.Error("restore outcome could not be recorded", "restore_id", id)
		return queue.Permanent(errors.New("restore outcome could not be recorded"))
	}
	action := "backup.restored"
	meta := map[string]any{"restore_id": id.String(), "backup_id": claimed.BackupID.String()}
	if code != "" {
		action = "backup.restore_failed"
		meta["code"] = code
	}
	s.auditRestore(bg, job, claimed, action, meta)
	s.Log.Info("restore finished", "restore_id", id, "backup_id", claimed.BackupID, "status", status, "code", code)
	return nil
}

// restoreNotStarted handles a request that is not queued: running means a crashed
// attempt (fail it, never rerun it: the key is gone, so there is no retry), and
// the scratch database that attempt recorded is removed; anything else is finished.
func (s *Service) restoreNotStarted(ctx context.Context, job db.Job, id uuid.UUID) error {
	r, err := s.DB.GetRestoreRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errors.New("read restore failed")
	}
	if r.Status != "running" {
		return nil
	}
	bg := context.WithoutCancel(ctx)
	if r.TargetDatabaseID.Valid {
		s.removeScratch(bg, job, r, r.TargetDatabaseID.UUID, contracts.BackupErrInterrupted)
	}
	if _, err := s.DB.FinishRestoreRequest(ctx, db.FinishRestoreRequestParams{
		ID: id, Status: "failed", ErrorCode: pgtype.Text{String: contracts.BackupErrInterrupted, Valid: true},
	}); err != nil {
		return errors.New("fail interrupted restore failed")
	}
	s.Log.Warn("restore was interrupted, not run again", "restore_id", id)
	return nil
}

// restore does everything between the claim and the result. "" is success.
func (s *Service) restore(ctx context.Context, job db.Job, r db.ClaimRestoreRequestRow, sealed []byte) string {
	if !job.ProjectID.Valid || job.ProjectID.UUID != r.ProjectID || !job.RequestedBy.Valid ||
		!r.UserID.Valid || r.UserID.UUID != job.RequestedBy.UUID {
		return contracts.DbErrForbidden
	}
	if !s.allowedFor(ctx, r.UserID.UUID, r.ProjectID, "backup.restore") {
		return contracts.DbErrForbidden
	}
	if r.Target != string(contracts.RestoreScratch) {
		return contracts.BackupErrUnsupported // restoring over the source database is not supported yet
	}
	b, err := s.DB.GetBackup(ctx, r.BackupID)
	if err != nil || b.ProjectID != r.ProjectID {
		return contracts.BackupErrObjectMissing
	}
	if b.DatabaseKind != string(contracts.DatabasePostgres) {
		return contracts.BackupErrUnsupported // Redis restore is not supported
	}
	if b.Status != string(contracts.BackupDone) || !b.ObjectKey.Valid || len(b.Sha256) != 32 {
		return contracts.BackupErrObjectMissing
	}
	if s.Docker == nil {
		return contracts.BackupErrNotConfigured
	}
	if len(sealed) == 0 || !r.KeyID.Valid {
		return contracts.BackupErrKeyExpired
	}
	id, code := s.openIdentity(sealed, r.KeyID.String)
	if code != "" {
		return code
	}
	t, _, err := LoadTarget(ctx, s.Q, s.Open, Net{RootCAs: s.RootCAs, AllowPrivate: s.AllowPrivate}, r.ProjectID)
	if err != nil {
		return CodeOf(err)
	}
	defer t.Close()

	wait := s.BusyWait
	if wait <= 0 {
		wait = BusyWait
	}
	release, err := RunGate.AcquireWithin(ctx, wait)
	if err != nil {
		return CodeOf(err)
	}
	defer release()

	// Pass 1: nothing is created and nothing applied until this passes.
	if err := s.verifyObject(ctx, t.Store, b.ObjectKey.String, b.Sha256, id); err != nil {
		return restoreCode(ctx, err)
	}
	s.Log.Info("restore verified", "restore_id", r.ID, "backup_id", b.ID)

	// Attempts: each makes a fresh scratch database. A failure that can change on
	// retry removes that (empty) database and tries again while the key is still
	// in this function's memory; anything else ends the restore.
	bg := context.WithoutCancel(ctx)
	limit := contracts.RestoreMaxAttempts
	if s.Scratch == nil {
		limit = 1 // nothing can remove the scratch database, so nothing may make a second
	}
	for attempt := 1; ; attempt++ {
		scratchID, code := s.restoreAttempt(ctx, r, b, t.Store, id, attempt)
		if code == "" {
			return ""
		}
		if !scratchID.Valid {
			return code // nothing was created
		}
		removed := s.removeScratch(bg, job, s.restoreRow(bg, r), scratchID.UUID, code)
		if !removed || !retryableRestoreCode(code) || attempt >= limit || ctx.Err() != nil {
			return code
		}
		if !s.allowedFor(ctx, r.UserID.UUID, r.ProjectID, "backup.restore") {
			return contracts.DbErrForbidden // the role was taken away between attempts
		}
		if !s.sleepBackoff(ctx, attempt) {
			return code
		}
		s.Log.Info("restore retrying", "restore_id", r.ID, "attempt", attempt+1, "after", code)
	}
}

// retryableRestoreCode says whether a failure after the scratch database existed
// can come out differently next time: the new database did not start, psql
// refused the apply, or the source could not be read. A wrong key, a damaged
// object, a refused role, a missing object, a timeout (it already took the whole
// deadline) and a cancelled agent cannot.
func retryableRestoreCode(code string) bool {
	switch code {
	case contracts.BackupErrScratchFailed, contracts.BackupErrRestoreFailed,
		contracts.BackupErrInternal, contracts.BackupErrEndpointUnreachable:
		return true
	}
	return false
}

// sleepBackoff waits RetryBackoff (doubling each attempt); false if ctx ended.
func (s *Service) sleepBackoff(ctx context.Context, attempt int) bool {
	d := s.RetryBackoff
	if d <= 0 {
		d = RestoreBackoff
	}
	t := time.NewTimer(d << (attempt - 1))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// restoreAttempt makes one scratch database and applies the object to it. The
// returned id is set once the database row exists (so the caller can remove it).
func (s *Service) restoreAttempt(ctx context.Context, r db.ClaimRestoreRequestRow, b db.Backup, st *Store, id *age.X25519Identity, attempt int) (uuid.NullUUID, string) {
	if n, err := s.DB.StartRestoreAttempt(ctx, db.StartRestoreAttemptParams{ID: r.ID, Attempt: int16(attempt)}); err != nil || n == 0 {
		return uuid.NullUUID{}, contracts.BackupErrInternal
	}
	scratch, code := s.createScratch(ctx, r, b)
	var made uuid.NullUUID
	if scratch.ID != uuid.Nil {
		made = uuid.NullUUID{UUID: scratch.ID, Valid: true}
	}
	if code != "" {
		return made, code
	}
	scratch, code = s.waitReady(ctx, scratch.ID)
	if code != "" {
		return made, code
	}
	img, err := dbmgr.ImageFor(scratch.Kind, scratch.Version)
	if err != nil || len(scratch.SealedPassword) == 0 || !scratch.KeyID.Valid || !scratch.ImageRef.Valid {
		return made, contracts.BackupErrScratchFailed
	}
	pw, err := s.Open(scratch.SealedPassword, scratch.KeyID.String)
	if err != nil {
		return made, contracts.BackupErrScratchFailed
	}
	if s.applyFault != nil {
		if code := s.applyFault(attempt); code != "" {
			return made, code
		}
	}
	// Pass 2: stream it again into psql, one transaction.
	return made, restoreCode(ctx, s.applyObject(ctx, st, b.ObjectKey.String, id, dumpTarget{
		name: "modulo-rs-" + strings.ReplaceAll(r.ID.String(), "-", "")[:20], image: scratch.ImageRef.String, user: img.User,
		network: dockerx.NetworkName(r.ProjectID.String()), host: scratch.Slug, password: pw.Value(),
	}))
}

// restoreRow is the request's current row (for its recorded target).
func (s *Service) restoreRow(ctx context.Context, r db.ClaimRestoreRequestRow) db.GetRestoreRequestRow {
	row, err := s.DB.GetRestoreRequest(ctx, r.ID)
	if err != nil {
		return db.GetRestoreRequestRow{ID: r.ID, ProjectID: r.ProjectID, BackupID: r.BackupID}
	}
	return row
}

// removeScratch deletes the empty scratch database of a failed attempt, and
// only the database the request recorded as its target (and made by this
// request: its slug is the request's own scratch name). It is the agent cleaning
// up its own artifact, not a user delete, so no role is needed; the removal itself
// is the normal database delete (container, volume, row). It is audited with the
// fixed failure code, never a secret. True means the database is gone.
func (s *Service) removeScratch(ctx context.Context, job db.Job, r db.GetRestoreRequestRow, scratchID uuid.UUID, code string) bool {
	if s.Scratch == nil || s.DB == nil {
		return false
	}
	if !r.TargetDatabaseID.Valid || r.TargetDatabaseID.UUID != scratchID {
		s.Log.Warn("scratch database is not the restore's recorded target; not removing it", "restore_id", r.ID)
		return false
	}
	row, err := s.DB.GetDatabase(ctx, scratchID)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		_, _ = s.DB.MarkRestoreScratchRemoved(ctx, db.MarkRestoreScratchRemovedParams{ID: r.ID, TargetDatabaseID: uuid.NullUUID{UUID: scratchID, Valid: true}})
		return true
	case err != nil:
		return false
	}
	if row.ProjectID != r.ProjectID || !isScratchSlugOf(row.Slug, r.ID) {
		s.Log.Warn("database is not a scratch database of this restore; not removing it", "restore_id", r.ID)
		return false
	}
	rctx, cancel := context.WithTimeout(ctx, cleanupWait)
	defer cancel()
	if err := s.Scratch.RemoveRestoreScratch(rctx, scratchID, r.ProjectID, row.Slug, job.RequestedBy); err != nil {
		s.Log.Error("removing the restore's scratch database failed", "restore_id", r.ID, "database_id", scratchID)
		return false
	}
	_, _ = s.DB.MarkRestoreScratchRemoved(ctx, db.MarkRestoreScratchRemovedParams{ID: r.ID, TargetDatabaseID: uuid.NullUUID{UUID: scratchID, Valid: true}})
	m, _ := json.Marshal(map[string]any{
		"restore_id": r.ID.String(), "database_id": scratchID.String(), "slug": row.Slug, "attempt": r.Attempt, "code": code,
	})
	if err := s.DB.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: uuid.NullUUID{UUID: r.ProjectID, Valid: true},
		Action: "backup.restore_scratch_removed", Target: pgtype.Text{String: scratchID.String(), Valid: true}, Metadata: m,
	}); err != nil {
		s.Log.Warn("restore audit failed", "restore_id", r.ID)
	}
	s.Log.Info("restore scratch database removed", "restore_id", r.ID, "database_id", scratchID, "attempt", r.Attempt, "code", code)
	return true
}

// isScratchSlugOf says whether slug is a scratch name ScratchSlug made for this
// restore request: it ends in "-restore-" and the request id's last 8 hex.
func isScratchSlugOf(slug string, restoreID uuid.UUID) bool {
	return strings.HasSuffix(slug, "-restore-"+strings.ReplaceAll(restoreID.String(), "-", "")[24:32])
}

// openIdentity opens the sealed key and parses it as an age identity. The JSON
// bytes and the opened value are wiped; errors are fixed codes.
func (s *Service) openIdentity(sealed []byte, keyID string) (*age.X25519Identity, string) {
	sec, err := s.Open(sealed, keyID)
	if err != nil {
		return nil, contracts.BackupErrKeyInvalid
	}
	buf := []byte(sec.Value())
	var in contracts.BackupRestoreInput
	err = json.Unmarshal(buf, &in)
	clear(buf)
	if err != nil {
		return nil, contracts.BackupErrKeyInvalid
	}
	key := []byte(strings.TrimSpace(in.PrivateKey))
	in.PrivateKey = ""
	id, err := ParseIdentity(string(key))
	clear(key)
	if err != nil {
		return nil, contracts.BackupErrKeyInvalid
	}
	return id, ""
}

// decryptStream builds ciphertext -> age -> gunzip over r. The error is a fixed code.
func decryptStream(r io.Reader, id age.Identity) (io.Reader, error) {
	dr, err := DecryptFrom(r, id)
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(dr)
	if err != nil {
		var e *Error
		if errors.As(err, &e) {
			return nil, e
		}
		return nil, fail(contracts.BackupErrCorrupt)
	}
	return &gunzipReader{zr: zr}, nil
}

// gunzipReader maps a gzip failure (a flipped byte, a truncated stream) to
// "corrupt"; an *Error from further down (key_mismatch, corrupt) keeps its code.
type gunzipReader struct{ zr *gzip.Reader }

func (g *gunzipReader) Read(p []byte) (int, error) {
	n, err := g.zr.Read(p)
	if err != nil && err != io.EOF {
		var e *Error
		if errors.As(err, &e) {
			return n, e
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return n, err
		}
		return n, fail(contracts.BackupErrCorrupt)
	}
	return n, err
}

// verifyObject is pass 1: read the whole object, check its sha256 against the
// row, decrypt it with the key, gunzip it, throw the plaintext away. A wrong key
// ends at the first bytes (key_mismatch); a flipped or cut byte fails age's
// chunk authentication or gzip's checksum, and an object swapped for another
// valid file fails the sha256 (corrupt).
func (s *Service) verifyObject(ctx context.Context, st *Store, key string, want []byte, id age.Identity) error {
	rc, err := st.Get(ctx, key)
	if err != nil {
		return objectErr(err)
	}
	defer rc.Close()
	h := sha256.New()
	pr, err := decryptStream(io.TeeReader(rc, h), id)
	if err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, pr); err != nil {
		return err
	}
	// Anything the decrypter did not consume (trailing junk) still counts.
	if _, err := io.Copy(io.Discard, io.TeeReader(rc, h)); err != nil {
		return err
	}
	if string(h.Sum(nil)) != string(want) {
		return fail(contracts.BackupErrCorrupt)
	}
	return nil
}

func objectErr(err error) error {
	if errors.Is(err, ErrNotFound) {
		return fail(contracts.BackupErrObjectMissing)
	}
	return err
}

type dumpTarget struct {
	name, image, user, network, host, password string
}

// applyObject is pass 2: stream the object, decrypted and gunzipped, into psql
// in a one-shot helper from the scratch database's own image. The password is
// the first stdin line.
func (s *Service) applyObject(ctx context.Context, st *Store, key string, id age.Identity, t dumpTarget) error {
	rc, err := st.Get(ctx, key)
	if err != nil {
		return objectErr(err)
	}
	defer rc.Close()
	pr, err := decryptStream(rc, id)
	if err != nil {
		return err
	}
	spec := dockerx.DumpHelperSpec(t.name, t.image, t.user, t.network, []string{"sh", "-c", restoreScript, "sh", t.host})
	if p := dockerx.DumpHelperHardeningProblems(spec); len(p) > 0 {
		return fail(contracts.BackupErrInternal) // never run a helper that is not hardened
	}
	deadline := s.ApplyDeadline
	if deadline <= 0 {
		deadline = ApplyDeadline
	}
	rd := &errReader{r: pr}
	exit, err := s.Docker.RunOneShotStream(ctx, spec, io.MultiReader(strings.NewReader(t.password+"\n"), rd), io.Discard, deadline)
	switch {
	case err == nil:
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, dockerx.ErrOneShotDeadline):
		return fail(contracts.BackupErrTimeout)
	case errors.Is(err, dockerx.ErrOneShotNotStarted):
		return fail(contracts.BackupErrScratchFailed)
	default:
		return fail(contracts.BackupErrInternal)
	}
	if rd.err != nil && !errors.Is(rd.err, io.EOF) {
		return rd.err // the object failed mid-read; whatever psql made of the cut stream does not count
	}
	switch exit {
	case 0:
		return nil
	case exitUnavailable:
		return fail(contracts.BackupErrScratchFailed)
	default:
		return fail(contracts.BackupErrRestoreFailed)
	}
}

// errReader remembers the first read error, so the caller can tell a source
// that failed from a helper that exited.
type errReader struct {
	r   io.Reader
	err error
}

func (e *errReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && e.err == nil {
		e.err = err
	}
	return n, err
}

func restoreCode(ctx context.Context, err error) string {
	if err == nil {
		return ""
	}
	if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return contracts.BackupErrTimeout
	}
	return CodeOf(err)
}

// createScratch inserts the new managed database (the same row the panel's
// "new database" makes) and queues its normal database_create job as the
// requester, whose role that job re-checks. The name is <base>-restore-<8 hex>.
func (s *Service) createScratch(ctx context.Context, r db.ClaimRestoreRequestRow, b db.Backup) (db.Database, string) {
	version := b.EngineVersion.String
	if _, err := dbmgr.ImageFor(string(contracts.DatabasePostgres), version); err != nil {
		version = "18" // an engine version Modulo no longer offers: the newest
	}
	def := contracts.DatabaseDefaultsFor(contracts.DatabasePostgres)
	slug := ScratchSlug(b.DatabaseSlug, r.ID)
	params := db.CreateDatabaseParams{
		ProjectID: r.ProjectID, Slug: slug, Kind: string(contracts.DatabasePostgres), Version: version,
		MemoryMb: int32(def.MemoryMB), CpuMillis: int32(def.CPUMillis), DiskQuotaMb: int32(def.DiskQuotaMB),
		CreatedVia: string(contracts.DatabaseViaPanel), CreatedBy: r.UserID,
	}
	row, err := s.insertScratch(ctx, params)
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23514" {
			return db.Database{}, contracts.BackupErrLimitReached
		}
		return db.Database{}, contracts.BackupErrInternal
	}
	set := db.SetRestoreTargetParams{ID: r.ID, TargetDatabaseID: uuid.NullUUID{UUID: row.ID, Valid: true}}
	if _, err := s.DB.SetRestoreTarget(ctx, set); err != nil {
		if _, err := s.DB.SetRestoreTarget(ctx, set); err != nil { // one more try: an unrecorded database is never removed
			return row, contracts.BackupErrInternal
		}
	}
	payload, _ := json.Marshal(contracts.DatabasePayload{DatabaseID: row.ID.String()})
	if _, err := s.DB.InsertJobForDatabaseIfNone(ctx, db.InsertJobForDatabaseIfNoneParams{
		Type: string(contracts.JobDatabaseCreate), Payload: payload,
		ProjectID: uuid.NullUUID{UUID: r.ProjectID, Valid: true}, RequestedBy: r.UserID,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return row, contracts.BackupErrInternal
	}
	return row, ""
}

// insertScratch inserts the row inside a transaction that first sets the name and
// role families (dbmgr.SetNewDatabaseFamilies), like every other insert into
// databases, so a scratch database gets the configured container, volume and role
// names (migrations 00013 and 00014 read the transaction settings). Without a pool
// (tests of other things) it is the plain insert.
func (s *Service) insertScratch(ctx context.Context, p db.CreateDatabaseParams) (db.Database, error) {
	if s.Pool == nil {
		return s.DB.CreateDatabase(ctx, p)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return db.Database{}, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := dbmgr.SetNewDatabaseFamilies(ctx, tx); err != nil {
		return db.Database{}, err
	}
	row, err := s.DB.WithTx(tx).CreateDatabase(ctx, p)
	if err != nil {
		return db.Database{}, err // a *pgconn.PgError stays visible to errors.As
	}
	if err := tx.Commit(ctx); err != nil {
		return db.Database{}, fmt.Errorf("commit: %w", err)
	}
	return row, nil
}

// ScratchSlug is the scratch database's name: the source database's slug cut to
// 13 characters, "-restore-", and 8 hex of the request id (30 at most, the
// databases.slug limit; no "--").
func ScratchSlug(base string, restoreID uuid.UUID) string {
	if len(base) > 13 {
		base = base[:13]
	}
	base = strings.TrimRight(base, "-")
	if base == "" {
		base = "db"
	}
	return fmt.Sprintf("%s-restore-%s", base, strings.ReplaceAll(restoreID.String(), "-", "")[24:32])
}

// waitReady polls the new database until database_create made it ready.
func (s *Service) waitReady(ctx context.Context, id uuid.UUID) (db.Database, string) {
	limit := s.ScratchWait
	if limit <= 0 {
		limit = ScratchWait
	}
	poll := s.ReadyPoll
	if poll <= 0 {
		poll = time.Second
	}
	deadline := time.NewTimer(limit)
	defer deadline.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		row, err := s.DB.GetDatabase(ctx, id)
		switch {
		case err != nil && ctx.Err() == nil:
			return row, contracts.BackupErrScratchFailed
		case err == nil && row.Status == string(contracts.DatabaseReady):
			return row, ""
		case err == nil && row.Status == string(contracts.DatabaseError):
			return row, contracts.BackupErrScratchFailed
		}
		select {
		case <-ctx.Done():
			return row, CodeOf(ctx.Err())
		case <-deadline.C:
			return row, contracts.BackupErrScratchFailed
		case <-tick.C:
		}
	}
}

// allowedFor is the role re-check for a requester: still allowed to sign in, and
// holds the action in the project.
func (s *Service) allowedFor(ctx context.Context, uid, projectID uuid.UUID, action string) bool {
	if access, err := authz.CheckSignIn(ctx, s.DB, uid); err != nil || access != authz.AccessAllowed {
		return false
	}
	isAdmin, err := s.DB.IsPlatformAdmin(ctx, uid)
	if err != nil {
		return false
	}
	role := ""
	if m, err := s.DB.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: projectID, UserID: uid}); err == nil {
		role = m.Role
	}
	return authz.Allowed(role, isAdmin, action)
}

// auditRestore records ids and fixed codes, never the key.
func (s *Service) auditRestore(ctx context.Context, job db.Job, r db.ClaimRestoreRequestRow, action string, meta map[string]any) {
	target := pgtype.Text{}
	if t, err := s.DB.GetRestoreRequest(ctx, r.ID); err == nil {
		meta["attempts"] = t.Attempt
		if t.TargetDatabaseID.Valid {
			target = pgtype.Text{String: t.TargetDatabaseID.UUID.String(), Valid: true}
		}
	}
	m, _ := json.Marshal(meta)
	if err := s.DB.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: job.ProjectID, Action: action, Target: target, Metadata: m,
	}); err != nil {
		s.Log.Warn("restore audit failed", "restore_id", r.ID)
	}
}

// RestoreSweepSource is the schedule source that nulls a sealed key nobody
// opened within 10 minutes (the agent was down, or the queue refused the job).
// It rides on the 5 minute backup_schedule tick and queues nothing.
func (s *Service) RestoreSweepSource() Source {
	return SourceFunc("restore_sweep", func(ctx context.Context, _ time.Time) (int, error) {
		if _, err := s.DB.SweepRestoreInputs(ctx); err != nil {
			return 0, errors.New("sweep restore keys failed")
		}
		return 0, nil
	})
}
