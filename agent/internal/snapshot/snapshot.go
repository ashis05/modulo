package snapshot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/ashis05/modulo/agent/internal/backup"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

// dumpDeadline bounds one dump helper. The cap keeps a snapshot small, so this
// is generous.
const dumpDeadline = 20 * time.Minute

// semWait bounds the wait for the dump slot: past it the snapshot fails with
// "busy" so one stuck dump cannot queue every project's releases behind it.
const semWait = 2 * time.Minute

// tooLargeFor is how long a database that blew the size cap is remembered, so a
// huge database is not dumped up to the cap again on every deploy.
const tooLargeFor = time.Hour

var (
	tooLargeMu sync.Mutex
	tooLarge   = map[uuid.UUID]time.Time{}
	// nowFn and semWaitFn are package vars so tests can move time.
	nowFn     = time.Now
	semWaitFn = func() time.Duration { return semWait }
)

func rememberTooLarge(id uuid.UUID) {
	tooLargeMu.Lock()
	defer tooLargeMu.Unlock()
	tooLarge[id] = nowFn()
}

func recentlyTooLarge(id uuid.UUID) bool {
	tooLargeMu.Lock()
	defer tooLargeMu.Unlock()
	t, ok := tooLarge[id]
	if !ok {
		return false
	}
	if nowFn().Sub(t) >= tooLargeFor {
		delete(tooLarge, id)
		return false
	}
	return true
}

// Package-wide on purpose: every Manager (the release step, a restore, the
// sweeper, the delete hooks) shares one dump at a time and one lock over the
// files and the prune/ready sequence.
var (
	sem = make(chan struct{}, 1)
	mu  sync.Mutex
)

// Config is what the Manager needs. New fills it from the agent's config.
type Config struct {
	// Dir is the snapshots directory (an absolute path without ..).
	Dir string
	// MaxBytes caps one dump before encryption; BudgetBytes caps all ready
	// snapshots together (their encrypted size).
	MaxBytes, BudgetBytes int64
	// Kept is how many ready snapshots of one kind a database keeps (3).
	Kept int
	// Deadline bounds the dump helper (default 20 minutes; tests shorten it).
	Deadline time.Duration
}

// Manager takes, opens, prunes and sweeps snapshots.
type Manager struct {
	d   deps.Deps
	cfg Config
	log *slog.Logger
	// Sem is the platform-wide dump limit. Tests may give their own.
	Sem chan struct{}
}

// New returns a Manager configured from d.Config (SNAPSHOT_DIR, SNAPSHOT_MAX_BYTES,
// SNAPSHOT_BUDGET_BYTES).
func New(d deps.Deps) *Manager {
	return NewWith(d, Config{
		Dir: d.Config.SnapshotDir, MaxBytes: d.Config.SnapshotMaxBytes, BudgetBytes: d.Config.SnapshotBudgetBytes,
		Kept: contracts.SnapshotsKept, Deadline: dumpDeadline,
	})
}

// NewWith returns a Manager with an explicit Config (tests).
func NewWith(d deps.Deps, c Config) *Manager {
	if c.Kept <= 0 {
		c.Kept = contracts.SnapshotsKept
	}
	if c.Deadline <= 0 {
		c.Deadline = dumpDeadline
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	return &Manager{d: d, cfg: c, log: log, Sem: sem}
}

// Request names what to snapshot. All three ids are checked against each other.
type Request struct {
	DatabaseID uuid.UUID
	AppID      uuid.UUID
	// RunID is the release_runs row the snapshot belongs to (a release, or a
	// restore for its safety copy). uuid.Nil leaves it unlinked.
	RunID uuid.UUID
	Kind  contracts.SnapshotKind
}

// Skip says why no snapshot was made, and that this is not a failure.
type Skip string

const (
	// SkipNone: a snapshot was taken.
	SkipNone Skip = ""
	// SkipTooLarge: the dump passed SNAPSHOT_MAX_BYTES.
	SkipTooLarge Skip = "too_large"
	// SkipBudget: the platform budget is full and nothing could be pruned to make room.
	SkipBudget Skip = "budget"
	// SkipNotPostgres: Redis (and any other kind) is not snapshotted. No row is written.
	SkipNotPostgres Skip = "not_postgres"
)

// Result is the outcome of Take when it did not fail.
type Result struct {
	// ID is the release_snapshots row (uuid.Nil for SkipNotPostgres).
	ID           uuid.UUID
	DatabaseSlug string
	// Skip is empty when the snapshot is ready.
	Skip Skip
	// Bytes is the size of the encrypted file; PlainBytes of the dump before encryption.
	Bytes, PlainBytes int64
	// Pruned is how many older snapshots were removed to make room.
	Pruned int
	// MaxBytes is the cap that applied (for the skip message).
	MaxBytes int64
}

// Ready reports whether a snapshot exists and a restore could use it.
func (r Result) Ready() bool { return r.Skip == SkipNone && r.ID != uuid.Nil }

// Line is the one log line for the release log, for a taken or skipped snapshot.
func (r Result) Line() string {
	switch r.Skip {
	case SkipNone:
		return fmt.Sprintf("Snapshot of %s taken (%s)", r.DatabaseSlug, HumanBytes(r.Bytes))
	case SkipTooLarge:
		return fmt.Sprintf("Snapshot of %s skipped: the database is larger than %s", r.DatabaseSlug, HumanBytes(r.MaxBytes))
	case SkipBudget:
		return fmt.Sprintf("Snapshot of %s skipped: the snapshot storage is full", r.DatabaseSlug)
	default:
		return fmt.Sprintf("Snapshot of %s skipped: not a Postgres database", r.DatabaseSlug)
	}
}

// HumanBytes writes n as "12.3 MB" (decimal units, one decimal).
func HumanBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGTPE"[exp])
}

// TakeForRelease takes the pre-release snapshot of one linked database (the deploy
// calls it for each link of the app, one after another, after the release_runs
// row exists). A nil error with Result.Skip set is a warning for the log; a
// non-nil error is a failure the caller must treat as blocking the release.
func (m *Manager) TakeForRelease(ctx context.Context, runID, appID, databaseID uuid.UUID) (Result, error) {
	return m.Take(ctx, Request{DatabaseID: databaseID, AppID: appID, RunID: runID, Kind: contracts.SnapshotPreRelease})
}

// TakeForRestore takes the safety copy before a restore. A failure must
// refuse the restore. A skip must too: without the safety copy there is no way back.
func (m *Manager) TakeForRestore(ctx context.Context, runID, appID, databaseID uuid.UUID) (Result, error) {
	return m.Take(ctx, Request{DatabaseID: databaseID, AppID: appID, RunID: runID, Kind: contracts.SnapshotPreRestore})
}

// Take makes one snapshot. Errors are *Error with a fixed code.
func (m *Manager) Take(ctx context.Context, req Request) (res Result, err error) {
	if err := checkDir(m.cfg.Dir); err != nil {
		return Result{}, fail(CodeNotConfigured)
	}
	if m.d.Docker == nil || m.d.Secrets == nil || m.d.Q == nil {
		return Result{}, fail(CodeNotConfigured)
	}
	if req.Kind != contracts.SnapshotPreRelease && req.Kind != contracts.SnapshotPreRestore {
		return Result{}, fail(contracts.BackupErrInternal)
	}
	row, err := m.d.Q.GetDatabase(ctx, req.DatabaseID)
	if err != nil {
		return Result{}, fail(CodeNotFound)
	}
	app, err := m.d.Q.GetApp(ctx, req.AppID)
	if err != nil || app.ProjectID != row.ProjectID {
		return Result{}, fail(CodeNotFound)
	}
	res.DatabaseSlug = row.Slug
	res.MaxBytes = m.cfg.MaxBytes
	if row.Kind != string(contracts.DatabasePostgres) {
		res.Skip = SkipNotPostgres
		return res, nil
	}
	if row.Status != string(contracts.DatabaseReady) || !row.ImageRef.Valid || row.ImageRef.String == "" {
		return res, fail(CodeNotReady)
	}
	major, err := strconv.Atoi(strings.TrimSpace(row.Version))
	if err != nil || major < 9 || major > 99 {
		return res, fail(contracts.BackupErrInternal)
	}
	img, err := dbmgr.ImageFor(row.Kind, row.Version)
	if err != nil {
		return res, fail(contracts.BackupErrNotConfigured)
	}
	ident, err := m.d.Secrets.AgeIdentity()
	if err != nil {
		return res, fail(CodeNoKey)
	}
	rec := ident.Recipient()
	pw, err := m.d.Secrets.OpenSealed(row.SealedPassword, row.KeyID.String)
	if err != nil {
		return res, fail(contracts.BackupErrDbUnavailable)
	}
	if err := m.ensureDir(); err != nil {
		return res, fail(CodeDisk)
	}

	// A database that was too large a moment ago is skipped without a dump.
	if recentlyTooLarge(row.ID) {
		res.Skip = SkipTooLarge
		return res, nil
	}

	// One dump at a time, platform-wide, and a bounded wait for the slot.
	wait := time.NewTimer(semWaitFn())
	defer wait.Stop()
	select {
	case m.Sem <- struct{}{}:
		defer func() { <-m.Sem }()
	case <-ctx.Done():
		return res, fail(contracts.BackupErrInterrupted)
	case <-wait.C:
		return res, fail(contracts.BackupErrBusy)
	}

	fileID := uuid.New()
	fileName := fileID.String() + ".dump.age"
	final, err := pathIn(m.cfg.Dir, fileName)
	if err != nil {
		return res, fail(contracts.BackupErrInternal)
	}
	tmp, err := pathIn(m.cfg.Dir, fileName+".tmp")
	if err != nil {
		return res, fail(contracts.BackupErrInternal)
	}
	ins, err := m.d.Q.InsertSnapshotWriting(ctx, db.InsertSnapshotWritingParams{
		DatabaseID: row.ID, AppID: app.ID, ProjectID: row.ProjectID,
		ReleaseRunID: uuid.NullUUID{UUID: req.RunID, Valid: req.RunID != uuid.Nil},
		Kind:         string(req.Kind), FileName: pgtype.Text{String: fileName, Valid: true},
	})
	if err != nil {
		return res, fail(contracts.BackupErrInternal)
	}
	res.ID = ins.ID
	// Whatever happens next, a row left 'writing' and a file left behind are
	// settled here (a crash is the sweeper's).
	var written *os.File
	defer func() {
		bg := context.WithoutCancel(ctx)
		if written != nil {
			_ = written.Close()
		}
		if err != nil || res.Skip != SkipNone {
			_ = os.Remove(tmp)
			_ = os.Remove(final)
		}
		if err != nil || res.Skip != SkipNone {
			status := string(contracts.SnapshotFailed)
			if res.Skip != SkipNone {
				status = string(contracts.SnapshotSkippedTooBig)
			}
			if _, uerr := m.d.Q.MarkSnapshotNotTaken(bg, db.MarkSnapshotNotTakenParams{Status: status, ID: ins.ID}); uerr != nil {
				m.log.Warn("snapshot row could not be settled", "snapshot_id", ins.ID)
			}
		}
	}()

	// Room in the budget: prune the oldest snapshot of the same project first
	// (never a pre_restore copy for a pre_release one), then of other projects;
	// if nothing can go, skip with a warning.
	pruned, ok, err := m.makeRoom(ctx, row.ProjectID, req.Kind)
	if err != nil {
		return res, fail(contracts.BackupErrInternal)
	}
	res.Pruned += pruned
	if !ok {
		res.Skip = SkipBudget
		m.log.Warn("snapshot skipped: the budget is full", "snapshot_id", ins.ID, "database_id", row.ID)
		return res, nil
	}

	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return res, fail(CodeDisk)
	}
	written = f
	hw := newHashWriter(f)
	enc, err := backup.EncryptTo(hw, rec)
	if err != nil {
		return res, fail(contracts.BackupErrInternal)
	}
	cw := &capWriter{w: enc, max: m.cfg.MaxBytes}
	produce, err := backup.DumpProducer(m.d.Docker, backup.DumpSpec{
		Name: "modulo-snap-" + strings.ReplaceAll(ins.ID.String(), "-", "")[:20], Kind: string(contracts.DatabasePostgres),
		Image: row.ImageRef.String, User: img.User, Network: dockerx.NetworkName(row.ProjectID.String()),
		Host: row.Slug, Password: pw.Value(), Deadline: m.cfg.Deadline, Custom: true,
	})
	if err != nil {
		return res, fail(contracts.BackupErrInternal)
	}
	perr := produce(ctx, cw)
	switch {
	case perr == nil:
	case errors.Is(perr, errTooLarge):
		rememberTooLarge(row.ID)
		res.Skip = SkipTooLarge
		m.log.Warn("snapshot skipped: the dump is over the limit", "snapshot_id", ins.ID, "database_id", row.ID)
		return res, nil
	case ctx.Err() != nil:
		return res, fail(contracts.BackupErrInterrupted)
	case errors.Is(perr, dockerx.ErrOneShotWrite):
		return res, fail(CodeDisk)
	default:
		code := backup.CodeOf(perr)
		m.log.Warn("snapshot dump failed", "snapshot_id", ins.ID, "database_id", row.ID, "code", code)
		return res, fail(code)
	}
	if err := enc.Close(); err != nil {
		if errors.Is(err, errTooLarge) {
			rememberTooLarge(row.ID)
			res.Skip = SkipTooLarge
			return res, nil
		}
		return res, fail(CodeDisk)
	}
	if err := f.Sync(); err != nil {
		return res, fail(CodeDisk)
	}
	if err := f.Close(); err != nil {
		written = nil
		return res, fail(CodeDisk)
	}
	written = nil
	if err := os.Rename(tmp, final); err != nil {
		return res, fail(CodeDisk)
	}
	syncDir(m.cfg.Dir)

	// Prune below Kept first (the DB trigger refuses a fourth ready one), then flip.
	mu.Lock()
	defer mu.Unlock()
	n, perr2 := m.pruneToLocked(ctx, row.ID, req.Kind, m.cfg.Kept-1, ins.ID)
	res.Pruned += n
	if perr2 != nil {
		return res, fail(contracts.BackupErrInternal)
	}
	affected, merr := m.d.Q.MarkSnapshotReady(ctx, db.MarkSnapshotReadyParams{
		ID: ins.ID, Bytes: pgtype.Int8{Int64: hw.n, Valid: true}, PlainBytes: pgtype.Int8{Int64: cw.n, Valid: true},
		Sha256: pgtype.Text{String: hexs(hw.h.Sum(nil)), Valid: true}, KeyID: pgtype.Text{String: backup.Fingerprint(rec.String()), Valid: true},
		PgMajor: pgtype.Int4{Int32: int32(major), Valid: true},
	})
	if merr != nil || affected != 1 {
		return res, fail(contracts.BackupErrInternal)
	}
	res.Bytes, res.PlainBytes = hw.n, cw.n
	m.log.Info("snapshot ready", "snapshot_id", ins.ID, "database_id", row.ID, "kind", string(req.Kind), "bytes", hw.n, "plain_bytes", cw.n)
	return res, nil
}

// makeRoom prunes until the sum of ready bytes plus one cap fits the budget.
// It prefers snapshots of the same project, then other projects', and never
// prunes a pre_restore safety copy to make room for a pre_release snapshot.
// ok is false when it does not fit and nothing more can be pruned.
func (m *Manager) makeRoom(ctx context.Context, projectID uuid.UUID, kind contracts.SnapshotKind) (pruned int, ok bool, err error) {
	mu.Lock()
	defer mu.Unlock()
	allowRestore := kind == contracts.SnapshotPreRestore
	for {
		sum, err := m.d.Q.SumReadySnapshotBytes(ctx)
		if err != nil {
			return pruned, false, err
		}
		if sum+m.cfg.MaxBytes <= m.cfg.BudgetBytes {
			return pruned, true, nil
		}
		old, err := m.d.Q.OldestPrunableSnapshotForRoom(ctx, db.OldestPrunableSnapshotForRoomParams{
			SameProject: true, ProjectID: projectID, AllowRestore: allowRestore,
		})
		if errors.Is(err, pgxNoRows) {
			old, err = m.d.Q.OldestPrunableSnapshotForRoom(ctx, db.OldestPrunableSnapshotForRoomParams{
				SameProject: false, ProjectID: projectID, AllowRestore: allowRestore,
			})
		}
		if errors.Is(err, pgxNoRows) {
			return pruned, false, nil
		}
		if err != nil {
			return pruned, false, err
		}
		if err := m.pruneOneLocked(ctx, old.ID); err != nil {
			return pruned, false, err
		}
		pruned++
	}
}

// pruneToLocked keeps the newest keep ready snapshots of (database, kind) and
// prunes the rest. except is never touched (the one being written is not ready
// yet, so it never appears; the parameter is a guard). mu must be held.
func (m *Manager) pruneToLocked(ctx context.Context, databaseID uuid.UUID, kind contracts.SnapshotKind, keep int, except uuid.UUID) (int, error) {
	rows, err := m.d.Q.ListReadySnapshotsForDatabase(ctx, db.ListReadySnapshotsForDatabaseParams{DatabaseID: databaseID, Kind: string(kind)})
	if err != nil {
		return 0, err
	}
	n := 0
	for i, r := range rows {
		if i < keep || r.ID == except {
			continue
		}
		if err := m.pruneOneLocked(ctx, r.ID); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// pruneOneLocked marks one ready row pruned, then deletes its file. A file that
// cannot be deleted stays for the sweeper (it has no live row any more).
func (m *Manager) pruneOneLocked(ctx context.Context, id uuid.UUID) error {
	name, err := m.d.Q.MarkSnapshotPruned(ctx, id)
	if err != nil {
		if errors.Is(err, pgxNoRows) {
			return nil // someone else pruned it
		}
		return err
	}
	if name.Valid {
		m.removeFile(name.String)
	}
	return nil
}

// removeFile deletes one snapshot file by name, only inside the directory.
func (m *Manager) removeFile(name string) {
	p, err := pathIn(m.cfg.Dir, name)
	if err != nil {
		m.log.Warn("snapshot file name refused", "reason", "not a snapshot name")
		return
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		m.log.Warn("snapshot file could not be removed")
	}
}

// ensureDir creates the directory (0700) and tightens one that is wider.
func (m *Manager) ensureDir() error {
	if err := checkDir(m.cfg.Dir); err != nil {
		return err
	}
	if err := os.MkdirAll(m.cfg.Dir, 0o700); err != nil {
		return err
	}
	st, err := os.Stat(m.cfg.Dir)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return ErrBadDir
	}
	if st.Mode().Perm() != 0o700 {
		return os.Chmod(m.cfg.Dir, 0o700)
	}
	return nil
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
