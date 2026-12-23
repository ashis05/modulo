package dbdump

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// dumpDeadline bounds one pg_dump (the helper is killed at it).
const dumpDeadline = 20 * time.Minute

// Exit codes the helper script uses for the two failures worth a name. They
// never carry text: the script reads pg_dump's stderr inside the container.
const (
	exitRLS         = 40
	exitUnavailable = 41
)

// script runs as `sh -c script sh <host>`. The password arrives on stdin, never
// env or argv. pg_dump's stderr goes to the container's memory-backed /tmp (it can
// name tables) and is only searched, never copied out. Host is $1.
const script = `IFS= read -r PGPASSWORD || exit 2
export PGPASSWORD PGOPTIONS='-c statement_timeout=0 -c idle_in_transaction_session_timeout=0 -c lock_timeout=0'
pg_dump --format=plain --no-owner --no-acl --compress=gzip:6 -h "$1" -p 5432 -U app -d app 2>/tmp/e
rc=$?
[ "$rc" -eq 0 ] && exit 0
grep -q 'row-level security' /tmp/e && exit 40
grep -qE 'could not translate host|Connection refused|could not connect|connection to server|password authentication failed|the database system is' /tmp/e && exit 41
exit "$rc"`

// sem is the platform-wide limit of one running dump. A second waits its turn.
var sem = make(chan struct{}, 1)

// Handler runs db_dump jobs.
type Handler struct {
	d deps.Deps
	// MaxBytes is the most gzip a dump may be (contracts.DumpMaxBytes; tests lower it).
	MaxBytes int64
	// Deadline bounds the helper (tests shorten it).
	Deadline time.Duration
	// Sem is the platform-wide concurrency limit; tests may give their own.
	Sem chan struct{}
}

// New returns the handler.
func New(d deps.Deps) *Handler {
	return &Handler{d: d, MaxBytes: contracts.DumpMaxBytes, Deadline: dumpDeadline, Sem: sem}
}

// outcome is how a dump ended: only a fixed code and counts.
type outcome struct {
	code   string // "" means ready
	chunks int
	bytes  int64
	ms     int64
	// shutdown: the agent is stopping; nothing is recorded as a normal failure.
	shutdown bool
}

func fail(code string) outcome { return outcome{code: code} }

// Handle is the db_dump job (action database.dump, checked by the queue and again here).
func (h *Handler) Handle(ctx context.Context, job db.Job) error {
	var p contracts.DbDumpPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(errors.New("db dump payload is not valid"))
	}
	id, err := uuid.Parse(p.DumpID)
	if err != nil {
		return queue.Permanent(errors.New("db dump id is not valid"))
	}
	// The atomic claim: the sealed key is handed over once. A row that is not
	// queued is never run again.
	claim, err := h.d.Q.ClaimDbDump(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return h.notClaimed(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("claim db dump: %w", err) // nothing ran: the queue may retry
	}

	oc := h.run(ctx, job, claim)
	bg := context.WithoutCancel(ctx)
	if oc.code != "" || oc.shutdown {
		// Whatever was stored is useless without a ready dump.
		if _, err := h.d.Q.DeleteDbDumpChunks(bg, id); err != nil {
			h.d.Log.Warn("db dump chunks could not be removed", "dump_id", id)
		}
		code := oc.code
		if oc.shutdown {
			code = contracts.BackupErrInterrupted
		}
		if _, err := h.d.Q.FinishDbDumpFailed(bg, db.FinishDbDumpFailedParams{ID: id, ErrorCode: pgtype.Text{String: code, Valid: true}}); err != nil {
			h.d.Log.Error("db dump failure could not be recorded", "dump_id", id)
			return queue.Permanent(errors.New("db dump outcome could not be recorded"))
		}
		h.d.Log.Info("db dump failed", "dump_id", id, "database_id", claim.DatabaseID, "code", code, "ms", oc.ms)
		return nil
	}
	n, err := h.d.Q.FinishDbDumpReady(bg, db.FinishDbDumpReadyParams{
		ID: id, ChunkCount: pgtype.Int4{Int32: int32(oc.chunks), Valid: true}, Bytes: pgtype.Int8{Int64: oc.bytes, Valid: true},
		TtlMinutes: contracts.DumpTTLMinutes,
	})
	if err != nil || n == 0 {
		_, _ = h.d.Q.DeleteDbDumpChunks(bg, id)
		h.d.Log.Error("db dump could not be marked ready", "dump_id", id)
		return queue.Permanent(errors.New("db dump outcome could not be recorded"))
	}
	h.audit(bg, job, claim, oc)
	h.d.Log.Info("db dump ready", "dump_id", id, "database_id", claim.DatabaseID, "chunks", oc.chunks, "bytes", oc.bytes, "ms", oc.ms)
	return nil
}

// notClaimed handles a dump that is not queued: running means a crashed attempt
// (fail it, never rerun), anything else is already finished.
func (h *Handler) notClaimed(ctx context.Context, id uuid.UUID) error {
	r, err := h.d.Q.GetDbDump(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the database was deleted
	}
	if err != nil {
		return fmt.Errorf("read db dump: %w", err)
	}
	if r.Status != "running" {
		return nil
	}
	_, _ = h.d.Q.DeleteDbDumpChunks(ctx, id)
	if _, err := h.d.Q.FinishDbDumpFailed(ctx, db.FinishDbDumpFailedParams{ID: id, ErrorCode: pgtype.Text{String: contracts.BackupErrInterrupted, Valid: true}}); err != nil {
		return fmt.Errorf("fail interrupted db dump: %w", err)
	}
	h.d.Log.Warn("db dump was interrupted, not run again", "dump_id", id)
	return nil
}

func (h *Handler) run(ctx context.Context, job db.Job, c db.ClaimDbDumpRow) outcome {
	// Checks that need no secret.
	if !c.UserID.Valid || !job.RequestedBy.Valid || c.UserID.UUID != job.RequestedBy.UUID {
		return fail(contracts.DbErrForbidden)
	}
	if !job.ProjectID.Valid || job.ProjectID.UUID != c.ProjectID {
		return fail(contracts.DbErrForbidden)
	}
	if !h.allowed(ctx, c) {
		return fail(contracts.DbErrForbidden)
	}
	row, err := h.d.Q.GetDatabase(ctx, c.DatabaseID)
	if err != nil || row.ProjectID != c.ProjectID {
		return fail(contracts.DbErrBadRequest)
	}
	if row.Kind != string(contracts.DatabasePostgres) || row.Status != string(contracts.DatabaseReady) {
		return fail(contracts.DbErrUnreachable)
	}
	img, err := dbmgr.ImageFor(row.Kind, row.Version)
	if err != nil || !row.ImageRef.Valid || row.ImageRef.String == "" {
		return fail(contracts.BackupErrNotConfigured)
	}
	if h.d.Secrets == nil || h.d.Docker == nil {
		return fail(contracts.BackupErrNotConfigured)
	}
	pub, ok := h.openKey(c)
	if !ok {
		return fail(contracts.DbErrBadRequest) // no key, no dump
	}
	pw, err := h.d.Secrets.OpenSealed(row.SealedPassword, row.KeyID.String)
	if err != nil {
		return fail(contracts.DbErrUnreachable)
	}

	// One dump at a time, platform-wide.
	select {
	case h.Sem <- struct{}{}:
		defer func() { <-h.Sem }()
	case <-ctx.Done():
		return outcome{shutdown: true}
	}

	spec := dockerx.DumpHelperSpec("modulo-dump-"+strings.ReplaceAll(c.ID.String(), "-", "")[:20], row.ImageRef.String, img.User,
		dockerx.NetworkName(c.ProjectID.String()), []string{"sh", "-c", script, "sh", row.Slug})
	if p := dockerx.DumpHelperHardeningProblems(spec); len(p) > 0 {
		h.d.Log.Error("dump helper spec is not hardened", "dump_id", c.ID, "problems", len(p))
		return fail(contracts.BackupErrInternal)
	}

	w := &chunker{ctx: ctx, q: h.d.Q, dumpID: c.ID, pub: pub, max: h.MaxBytes}
	stdin := strings.NewReader(pw.Value() + "\n")
	start := time.Now()
	exit, err := h.d.Docker.RunOneShotStream(ctx, spec, stdin, w, h.Deadline)
	ms := time.Since(start).Milliseconds()
	switch {
	case err == nil:
	case errors.Is(err, errTooLarge):
		return outcome{code: contracts.BackupErrTooLarge, ms: ms}
	case ctx.Err() != nil:
		return outcome{shutdown: true, ms: ms}
	case errors.Is(err, dockerx.ErrOneShotDeadline):
		return outcome{code: contracts.BackupErrTimeout, ms: ms}
	case errors.Is(err, dockerx.ErrOneShotNotStarted):
		h.d.Log.Warn("dump helper could not be started", "dump_id", c.ID)
		return outcome{code: contracts.BackupErrDbUnavailable, ms: ms}
	default:
		// ErrOneShotWrite (a failed chunk insert) and anything else: a fixed code.
		h.d.Log.Warn("dump helper failed", "dump_id", c.ID, "write", errors.Is(err, dockerx.ErrOneShotWrite))
		return outcome{code: contracts.BackupErrInternal, ms: ms}
	}
	switch exit {
	case 0:
	case exitRLS:
		return outcome{code: contracts.BackupErrRlsForced, ms: ms}
	case exitUnavailable:
		return outcome{code: contracts.BackupErrDbUnavailable, ms: ms}
	default:
		h.d.Log.Warn("pg_dump exited with an error", "dump_id", c.ID, "exit", exit)
		return outcome{code: contracts.BackupErrDumpFailed, ms: ms}
	}
	if err := w.flush(); err != nil {
		if errors.Is(err, errTooLarge) {
			return outcome{code: contracts.BackupErrTooLarge, ms: ms}
		}
		if ctx.Err() != nil {
			return outcome{shutdown: true, ms: ms}
		}
		return outcome{code: contracts.BackupErrInternal, ms: ms}
	}
	if w.chunks == 0 || w.total == 0 {
		return outcome{code: contracts.BackupErrDumpFailed, ms: ms}
	}
	return outcome{chunks: w.chunks, bytes: w.total, ms: ms}
}

// allowed re-checks that the requester still passes the sign-in gate and has the role.
func (h *Handler) allowed(ctx context.Context, c db.ClaimDbDumpRow) bool {
	if access, err := authz.CheckSignIn(ctx, h.d.Q, c.UserID.UUID); err != nil || access != authz.AccessAllowed {
		return false
	}
	isAdmin, err := h.d.Q.IsPlatformAdmin(ctx, c.UserID.UUID)
	if err != nil {
		return false
	}
	role := ""
	if r, err := h.d.Q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: c.ProjectID, UserID: c.UserID.UUID}); err == nil {
		role = r.Role
	}
	return authz.Allowed(role, isAdmin, "database.dump")
}

// openKey opens the sealed input (already cleared in the row by the claim) and
// returns the panel's public key.
func (h *Handler) openKey(c db.ClaimDbDumpRow) (*[32]byte, bool) {
	if len(c.SealedInput) == 0 || h.d.Secrets == nil {
		return nil, false
	}
	sec, err := h.d.Secrets.OpenSealed(c.SealedInput, c.KeyID.String)
	if err != nil {
		return nil, false
	}
	var in contracts.DbDumpInput
	dec := json.NewDecoder(strings.NewReader(sec.Value()))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		return nil, false
	}
	raw, err := base64.StdEncoding.DecodeString(in.ResultKey)
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	var pub [32]byte
	copy(pub[:], raw)
	return &pub, true
}

// audit records that a dump was made: sizes and ids, never content.
func (h *Handler) audit(ctx context.Context, job db.Job, c db.ClaimDbDumpRow, oc outcome) {
	meta, _ := json.Marshal(map[string]any{
		"dump_id": c.ID.String(), "chunks": oc.chunks, "bytes": oc.bytes, "ms": oc.ms,
	})
	err := h.d.Q.InsertAudit(ctx, db.InsertAuditParams{
		ActorID: job.RequestedBy, ProjectID: job.ProjectID, Action: "database.dump_made",
		Target: pgtype.Text{String: c.DatabaseID.String(), Valid: true}, Metadata: meta,
	})
	if err != nil {
		h.d.Log.Warn("db dump audit failed", "dump_id", c.ID)
	}
}
