package dbbrowser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dbq"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Codes this package adds to contracts' fixed list (db_requests.error_code allows [a-z_]{3,24}).
const (
	codeNotConfigured = "not_configured"
	codeInternal      = "internal"
	codeCancelled     = "cancelled"
)

// helper sizes and timing
const (
	helperUser = "65532:65532"
	// stdout cap: the 2 MiB result plus the per-line overhead of the JSON lines.
	helperMaxOut = contracts.DbResultMaxBytes + 256<<10
	// the hard kill comes this long after the helper's own deadline.
	killGrace = 5 * time.Second
)

var codeRe = regexp.MustCompile(`^([a-z_]{3,24}|sqlstate:[0-9A-Z]{5})$`)

// AdminExecFunc is dbmgr.AdminExec; tests replace it.
type AdminExecFunc func(ctx context.Context, d deps.Deps, row db.Database, script string) (string, error)

// Handler runs db_read and db_write jobs.
type Handler struct {
	d     deps.Deps
	lim   *limiter
	Admin AdminExecFunc
	// Poll is how often a running request is checked for a cancel (1 s).
	Poll time.Duration
}

var sharedLimiter = newLimiter(maxHelpers, maxWait)

// New returns the handler. The limiter is shared by every Handler: the 3 helper
// limit is platform-wide.
func New(d deps.Deps) *Handler {
	return &Handler{d: d, lim: sharedLimiter, Admin: dbmgr.AdminExec, Poll: time.Second}
}

// Read handles a db_read job (action database.read).
func (h *Handler) Read(ctx context.Context, job db.Job) error {
	return h.handle(ctx, job, "read")
}

// Write handles a db_write job (action database.write).
func (h *Handler) Write(ctx context.Context, job db.Job) error {
	return h.handle(ctx, job, "write")
}

// outcome is how a request ended. Only fixed codes and counts: never SQL, values or error text.
type outcome struct {
	status string // done | failed | cancelled | refused
	code   string
	rows   int
	bytes  int
	ms     int
	body   *contracts.DbResultBody // sealed to resultKey when both are set
	// statements in the run and whether it needed the typed name (audit only)
	stmts       int
	destructive bool
}

func refused(code string) outcome { return outcome{status: "refused", code: code} }
func failed(code string) outcome  { return outcome{status: "failed", code: code} }

func (h *Handler) handle(ctx context.Context, job db.Job, jobMode string) error {
	var p contracts.DbRequestPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(errors.New("db request payload is not valid"))
	}
	id, err := uuid.Parse(p.RequestID)
	if err != nil {
		return queue.Permanent(errors.New("db request id is not valid"))
	}
	// The atomic claim. A row that is not queued is never run again: a retried
	// write would be a double write.
	req, err := h.d.Q.ClaimDbRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return h.notClaimed(ctx, id, jobMode)
	}
	if err != nil {
		return fmt.Errorf("claim db request: %w", err) // nothing ran: the queue may retry
	}
	var resultKey []byte
	var slug string
	var dbRow db.Database
	oc := h.run(ctx, job, jobMode, req, &resultKey, &slug, &dbRow)
	if oc.status == "" { // the agent is shutting down mid-run: leave the row running
		return ctx.Err()
	}
	if err := h.finish(ctx, req, oc, resultKey); err != nil {
		h.d.Log.Error("db request could not be recorded", "request_id", id)
		return queue.Permanent(errors.New("db request outcome could not be recorded"))
	}
	if jobMode == "write" {
		h.audit(ctx, job, req, dbRow, oc)
	}
	h.d.Log.Info("db request", "request_id", id, "op", req.Op, "database_id", req.DatabaseID,
		"status", oc.status, "code", oc.code, "rows", oc.rows, "bytes", oc.bytes, "ms", oc.ms)
	return nil
}

// notClaimed handles a request that is not queued: running means a crashed
// attempt (fail it, never rerun), anything else is already finished.
func (h *Handler) notClaimed(ctx context.Context, id uuid.UUID, jobMode string) error {
	r, err := h.d.Q.GetDbRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the database was deleted
	}
	if err != nil {
		return fmt.Errorf("read db request: %w", err)
	}
	if r.Status != "running" {
		return nil
	}
	if _, err := h.d.Q.FinishDbRequest(ctx, db.FinishDbRequestParams{
		Status: "failed", ErrorCode: pgtype.Text{String: contracts.DbErrInterrupted, Valid: true}, ID: id,
	}); err != nil {
		return fmt.Errorf("fail interrupted db request: %w", err)
	}
	h.d.Log.Warn("db request was interrupted, not run again", "request_id", id, "op", r.Op)
	return nil
}

// staleHelperMsg is what a batch says when the helper image is older than the agent. It
// ran nothing: the helper refuses before it opens a connection.
const staleHelperMsg = "the database helper image is older than this agent and does not know batch edits; nothing ran. An admin must set DBQ_IMAGE to the current modulo-dbq digest and run docker compose pull"

// explainStaleHelper: the agent already checked a batch (BatchProblem), so a helper that
// cannot even read it is an older image (pinned by DBQ_IMAGE) that predates batches.
func explainStaleHelper(in contracts.DbRequestInput, oc outcome) outcome {
	if len(in.Batch) > 0 && oc.code == contracts.DbErrBadRequest && oc.body != nil && oc.body.Error != nil &&
		oc.body.Error.Message == dbq.DecodeProblem {
		oc.body.Error = &contracts.DbError{Message: staleHelperMsg}
	}
	return oc
}

func (h *Handler) run(ctx context.Context, job db.Job, jobMode string, req db.DbRequest, resultKey *[]byte, slug *string, dbRow *db.Database) outcome {
	// A migrations_read job is a read of op migrations.read, and nothing else may use that op.
	if (jobMode == modeMigrations) != (req.Op == string(contracts.DbOpMigrationsRead)) {
		return refused(contracts.DbErrRefused)
	}
	if jobMode == modeMigrations {
		jobMode = "read"
	}
	// Checks that need no secret.
	if req.Mode != jobMode {
		return refused(contracts.DbErrRefused)
	}
	if !req.UserID.Valid || !job.RequestedBy.Valid || req.UserID.UUID != job.RequestedBy.UUID {
		return refused(contracts.DbErrForbidden)
	}
	if !job.ProjectID.Valid || job.ProjectID.UUID != req.ProjectID {
		return refused(contracts.DbErrForbidden)
	}
	action := "database.read"
	if jobMode == "write" {
		action = "database.write"
	}
	if !h.allowed(ctx, req, action) {
		return refused(contracts.DbErrForbidden)
	}
	row, err := h.d.Q.GetDatabase(ctx, req.DatabaseID)
	if err != nil || row.ProjectID != req.ProjectID {
		return failed(contracts.DbErrBadRequest)
	}
	*dbRow = row
	*slug = row.Slug
	if strings.HasPrefix(req.Op, "redis.") != (row.Kind == string(contracts.DatabaseRedis)) {
		return failed(contracts.DbErrBadRequest)
	}
	// Open the input and clear it at once: the sealed copy is not needed again.
	in, ok := h.openInput(ctx, req)
	if !ok {
		return failed(contracts.DbErrBadRequest)
	}
	key, err := base64.StdEncoding.DecodeString(in.ResultKey)
	if err != nil || len(key) != 32 {
		return failed(contracts.DbErrBadRequest) // no key, no result
	}
	*resultKey = key
	withMsg := func(oc outcome, msg string) outcome {
		oc.body = &contracts.DbResultBody{Error: &contracts.DbError{Message: msg}}
		return oc
	}
	if string(in.Op) != req.Op || in.Op.IsWrite() != (jobMode == "write") {
		return withMsg(failed(contracts.DbErrBadRequest), "the request does not match its operation")
	}
	if row.Status != string(contracts.DatabaseReady) {
		return withMsg(refused(contracts.DbErrUnreachable), "the database is not ready")
	}
	if jobMode == "write" && row.ReadOnlyGuard {
		return withMsg(refused(contracts.DbErrReadOnlyGuard), "the database is over its disk quota; writes are off until it is back under")
	}
	if h.d.Config.DBQImage == "" {
		return withMsg(refused(codeNotConfigured), "the database browser is not set up on this server")
	}
	if in.Op == contracts.DbOpMigrationsRead {
		return h.runMigrations(ctx, req, row, in)
	}
	reassign := false
	nStmts, destructive := 0, false
	if in.Op == contracts.DbOpPgExec && len(in.Batch) > 0 {
		// The grid's Apply: INSERT, UPDATE and DELETE only, one transaction, simple
		// confirm. BatchProblem refuses anything destructive, so no typed name is needed.
		if msg := dbq.BatchProblem(&in); msg != "" {
			return withMsg(refused(contracts.DbErrRefused), msg)
		}
		nStmts = len(in.Batch)
	} else if in.Op == contracts.DbOpPgExec {
		stmts, err := dbq.Split(in.SQL)
		if err != nil {
			return withMsg(refused(contracts.DbErrRefused), err.Error())
		}
		if len(stmts) == 0 {
			return withMsg(failed(contracts.DbErrBadRequest), "empty statement")
		}
		if msg := dbq.Refusal(stmts, true, len(in.Params)); msg != "" {
			return withMsg(refused(contracts.DbErrRefused), msg)
		}
		nStmts = len(stmts)
		for _, q := range stmts {
			cl := dbq.Classify(q)
			destructive = destructive || cl.Destructive
			if cl.Verb != "INSERT" && cl.Verb != "UPDATE" && cl.Verb != "DELETE" {
				reassign = true
			}
		}
		if destructive && (in.Confirm != "typed" || in.TypedName != row.Slug) {
			return withMsg(refused(contracts.DbErrNeedsConfirm), "this run can destroy data: type the database name to confirm")
		}
	}
	rel, ok := h.lim.acquire(ctx, row.ID)
	if !ok {
		if ctx.Err() != nil {
			return outcome{}
		}
		return withMsg(refused(contracts.DbErrBusy), "too many queries are running; try again in a moment")
	}
	defer rel()

	oc := h.runHelper(ctx, req, row, in)
	oc.stmts, oc.destructive = nStmts, destructive
	oc = explainStaleHelper(in, oc)
	// A write that is DDL or "other" may have made objects owned by the rw role:
	// give them to app so the application can use them.
	if jobMode == "write" && oc.status == "done" && in.Op == contracts.DbOpPgExec && reassign {
		if _, err := h.Admin(ctx, h.d, row, "\\connect app\nREASSIGN OWNED BY "+contracts.DatabaseRole(row.RolePrefix, "rw")+" TO app;\n"); err != nil {
			h.d.Log.Warn("reassign owned failed", "request_id", req.ID, "database_id", row.ID)
		}
	}
	return oc
}

// allowed re-checks that the requester still passes the sign-in gate and has the role.
func (h *Handler) allowed(ctx context.Context, req db.DbRequest, action string) bool {
	// A failed check is a refusal, never a pass.
	if access, err := authz.CheckSignIn(ctx, h.d.Q, req.UserID.UUID); err != nil || access != authz.AccessAllowed {
		return false
	}
	isAdmin, err := h.d.Q.IsPlatformAdmin(ctx, req.UserID.UUID)
	if err != nil {
		return false
	}
	role := ""
	if r, err := h.d.Q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: req.ProjectID, UserID: req.UserID.UUID}); err == nil {
		role = r.Role
	}
	return authz.Allowed(role, isAdmin, action)
}

func (h *Handler) openInput(ctx context.Context, req db.DbRequest) (contracts.DbRequestInput, bool) {
	var in contracts.DbRequestInput
	if len(req.SealedInput) == 0 || h.d.Secrets == nil {
		return in, false
	}
	sec, err := h.d.Secrets.OpenSealed(req.SealedInput, req.KeyID.String)
	_ = h.d.Q.NullDbRequestInput(ctx, req.ID)
	if err != nil {
		return in, false
	}
	dec := json.NewDecoder(strings.NewReader(sec.Value()))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		return in, false
	}
	return in, true
}

func (h *Handler) runHelper(ctx context.Context, req db.DbRequest, row db.Database, in contracts.DbRequestInput) outcome {
	return h.runHelperFor(ctx, req, row, in, helperDeadlineFor(in.Op))
}

// runHelperFor is runHelper with the helper's own deadline given by the caller.
func (h *Handler) runHelperFor(ctx context.Context, req db.DbRequest, row db.Database, in contracts.DbRequestInput, helperDeadline time.Duration) outcome {
	isWrite := in.Op.IsWrite()
	sealed, user := row.SealedRoPassword, contracts.DatabaseRole(row.RolePrefix, "ro")
	if isWrite {
		sealed, user = row.SealedRwPassword, contracts.DatabaseRole(row.RolePrefix, "rw")
	}
	pw, err := h.d.Secrets.OpenSealed(sealed, row.KeyID.String)
	if err != nil {
		return failed(contracts.DbErrUnreachable)
	}
	engine, port, dbName := "postgres", 5432, "app"
	if row.Kind == string(contracts.DatabaseRedis) {
		engine, port, dbName = "redis", 6379, ""
	}
	mode := "read"
	if isWrite {
		mode = "write"
	}
	dreq := contracts.DbqRequest{
		Engine: engine, Host: row.Slug, Port: port, Database: dbName, User: user, Password: pw.Value(),
		Mode: mode, Input: in, DeadlineMS: int(helperDeadline / time.Millisecond),
	}
	stdin, err := json.Marshal(dreq)
	dreq.Password = ""
	if err != nil {
		return failed(codeInternal)
	}
	defer func() {
		for i := range stdin {
			stdin[i] = 0
		}
	}()
	spec := helperSpec(h.d.Config.DBQImage, req)
	if p := dockerx.HelperHardeningProblems(spec); len(p) > 0 {
		h.d.Log.Error("helper spec is not hardened", "request_id", req.ID, "problems", len(p))
		return failed(codeInternal)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	inflight.add(req.ID, cancel)
	defer inflight.remove(req.ID)
	stopPoll := h.pollCancel(runCtx, req.ID, cancel)
	defer stopPoll()

	// The helper image may not be on this server (an update changed DBQ_IMAGE):
	// get it first. Nothing has run yet, so a failure here means "not applied".
	if err := ensureImage(runCtx, h.d.Docker, spec.Image); err != nil {
		switch {
		case ctx.Err() != nil:
			return outcome{} // shutting down
		case runCtx.Err() != nil:
			return outcome{status: "cancelled", code: codeCancelled} // the panel cancelled; nothing ran
		}
		reason := reasonOf(err, pw.Value())
		h.d.Log.Warn("database browser helper image is missing and the pull failed: pull it on the server (docker compose pull)", "request_id", req.ID, "reason", reason)
		oc := refused(codeNotConfigured)
		oc.body = &contracts.DbResultBody{Error: &contracts.DbError{Message: "the database browser's helper image is not on this server and the agent cannot pull it (a private image needs the host's login): an admin must run docker compose pull on the server; nothing ran"}}
		return oc
	}

	start := time.Now()
	stdout, exit, err := h.d.Docker.RunOneShot(runCtx, spec, stdin, helperMaxOut, helperDeadline+killGrace)
	ms := int(time.Since(start).Milliseconds())
	unknown := codeInternal // a write that may or may not have run is "interrupted"
	if isWrite {
		unknown = contracts.DbErrInterrupted
	}
	switch {
	case err == nil:
	case errors.Is(err, dockerx.ErrOneShotOutputCap):
		oc := failed(contracts.DbErrTooLarge)
		oc.ms = ms
		return oc
	case errors.Is(err, dockerx.ErrOneShotDeadline):
		oc := failed(contracts.DbErrTimeout)
		if isWrite {
			oc.code = contracts.DbErrInterrupted
		}
		oc.ms = ms
		return oc
	case runCtx.Err() != nil && ctx.Err() == nil:
		// The panel cancelled it and the helper was killed (the database ends the
		// query when its client drops). A write may already have committed, so it
		// is never reported as "cancelled" (which would claim it did not run).
		if isWrite {
			oc := failed(contracts.DbErrInterrupted)
			oc.ms = ms
			return oc
		}
		return outcome{status: "cancelled", code: codeCancelled, ms: ms}
	case ctx.Err() != nil:
		return outcome{} // shutting down
	default:
		reason := reasonOf(err, pw.Value())
		if errors.Is(err, dockerx.ErrOneShotNotStarted) {
			// Create or attach failed: the container never started, so a write
			// did not happen. Say so, rather than "interrupted".
			h.d.Log.Warn("database browser helper could not be created", "request_id", req.ID, "reason", reason)
			oc := refused(contracts.DbErrUnreachable)
			oc.ms = ms
			oc.body = &contracts.DbResultBody{Error: &contracts.DbError{Message: "the query helper could not be started; nothing ran"}}
			return oc
		}
		h.d.Log.Warn("database browser helper failed", "request_id", req.ID, "reason", reason)
		oc := failed(unknown)
		oc.ms = ms
		return oc
	}
	oc := parseHelper(stdout, exit, unknown)
	if oc.ms == 0 {
		oc.ms = ms
	}
	return oc
}

// helperDeadlineFor is the helper's own deadline per operation; the agent's hard
// kill comes killGrace later.
func helperDeadlineFor(op contracts.DbOp) time.Duration {
	switch op {
	case contracts.DbOpPgExec:
		return 30 * time.Second
	case contracts.DbOpPgQuery:
		return 20 * time.Second
	case contracts.DbOpPgCount:
		return 8 * time.Second
	case contracts.DbOpRedisScan, contracts.DbOpRedisKey, contracts.DbOpRedisDel, contracts.DbOpRedisExpire:
		return 10 * time.Second
	}
	return 15 * time.Second
}

func helperSpec(image string, req db.DbRequest) dockerx.ContainerSpec {
	return dockerx.ContainerSpec{
		Name:            "modulo-dbq-" + strings.ReplaceAll(req.ID.String(), "-", "")[:20],
		Image:           image,
		User:            helperUser,
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       dockerx.HelperPids,
		Memory:          dockerx.HelperMemory,
		NanoCPUs:        dockerx.HelperNanoCPUs,
		Network:         dockerx.NetworkName(req.ProjectID.String()),
		Labels:          map[string]string{contracts.LabelDbq: "1"},
		// Driver "none": the helper prints a result that holds row data, and a
		// json-file log would keep a copy on disk. Attach still streams stdout.
		LogConfig:  dockerx.LogConfig{Type: "none"},
		AutoRemove: true,
	}
}

// pollCancel checks the row once a second while the helper runs; the
// notification path (StartSweeper) is the fast one.
func (h *Handler) pollCancel(ctx context.Context, id uuid.UUID, cancel context.CancelFunc) (stop func()) {
	done := make(chan struct{})
	every := h.Poll
	if every <= 0 {
		every = time.Second
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				c, err := h.d.Q.GetDbRequestCancel(ctx, id)
				if err == nil && c.CancelRequested {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// parseHelper turns the helper's JSON lines into the result body and the outcome.
func parseHelper(stdout []byte, exit int, unknown string) outcome {
	body := &contracts.DbResultBody{}
	oc := outcome{status: "done", bytes: len(stdout)}
	dec := json.NewDecoder(bytes.NewReader(stdout))
	final := false
	var cur *contracts.DbStatementResult // the statement being read, in runs of several
	for {
		var l contracts.DbqLine
		if err := dec.Decode(&l); err != nil {
			if !errors.Is(err, io.EOF) {
				final = false
			}
			break
		}
		switch l.T {
		case "stmt":
			body.Statements = append(body.Statements, contracts.DbStatementResult{})
			cur = &body.Statements[len(body.Statements)-1]
		case "end":
			if cur != nil {
				cur.Truncated, cur.RowCount, cur.Command = l.Truncated, l.RowCount, l.Command
				body.Truncated = body.Truncated || l.Truncated
				cur = nil
			}
		case "head":
			if cur != nil {
				cur.Columns = l.Columns
			} else {
				body.Columns = l.Columns
			}
		case "row":
			if cur != nil {
				cur.Rows = append(cur.Rows, l.Cells)
			} else {
				body.Rows = append(body.Rows, l.Cells)
			}
		case "foot":
			final = true
			if l.Body != nil {
				*body = *l.Body
			}
			body.Truncated = body.Truncated || l.Truncated
			if l.RowCount != nil {
				body.RowCount = l.RowCount
			}
			if l.Command != "" {
				body.Command = l.Command
			}
			body.MS = l.MS
		case "err":
			final = true
			body.Error = l.Error
			body.FailedStatement = l.Index
			body.Applied = l.Applied
			body.MS = l.MS
			oc.code = safeCode(l.Code)
			switch oc.code {
			case contracts.DbErrRefused, contracts.DbErrForbidden, contracts.DbErrNeedsConfirm, contracts.DbErrReadOnlyGuard, contracts.DbErrBusy:
				oc.status = "refused"
			case codeCancelled:
				oc.status = "cancelled"
				if unknown == contracts.DbErrInterrupted { // a write: it may have committed
					oc.status, oc.code = "failed", contracts.DbErrInterrupted
				}
			default:
				oc.status = "failed"
			}
		}
	}
	if !final {
		// No last line: the helper died or was cut off. A write may have run.
		oc = failed(unknown)
		oc.bytes = len(stdout)
		return oc
	}
	oc.ms = body.MS
	switch {
	case len(body.Statements) > 0:
		for _, st := range body.Statements {
			if st.RowCount != nil {
				oc.rows += int(*st.RowCount)
			}
		}
	case body.RowCount != nil:
		oc.rows = int(*body.RowCount)
	case len(body.Rows) > 0:
		oc.rows = len(body.Rows)
	case len(body.Keys) > 0:
		oc.rows = len(body.Keys)
	}
	oc.body = body
	return oc
}

// safeCode keeps only fixed codes: the database CHECK allows nothing else, and a
// helper (or a bug) must never smuggle text into db_requests.
func safeCode(c string) string {
	if codeRe.MatchString(c) {
		return c
	}
	return codeInternal
}

// finish seals the body to the request's key and, in one transaction, stores the
// result, finishes the row and notifies the panel (ids only).
func (h *Handler) finish(ctx context.Context, req db.DbRequest, oc outcome, resultKey []byte) error {
	var sealed []byte
	if oc.body != nil && len(resultKey) == 32 {
		b, err := json.Marshal(oc.body)
		if err != nil {
			return fmt.Errorf("encode result: %w", err)
		}
		if len(b) > contracts.DbResultMaxBytes {
			oc.status, oc.code, oc.body = "failed", contracts.DbErrTooLarge, nil
		} else if sealed, err = secrets.Seal(resultKey, b); err != nil {
			return fmt.Errorf("seal result: %w", err)
		}
	}
	// finish with the context that survives a shutdown for a moment: the request
	// must not stay "running" after the helper has ended.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := h.d.Pool.Begin(fctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(fctx)
	q := h.d.Q.WithTx(tx)
	if sealed != nil {
		if err := q.InsertDbResult(fctx, db.InsertDbResultParams{RequestID: req.ID, SealedBody: sealed}); err != nil {
			return err
		}
	}
	if (oc.status == "failed" || oc.status == "refused") && oc.code == "" {
		oc.code = codeInternal // a failed or refused request always has a code
	}
	p := db.FinishDbRequestParams{Status: oc.status, ID: req.ID}
	if oc.code != "" {
		p.ErrorCode = pgtype.Text{String: oc.code, Valid: true}
	}
	if oc.status == "done" || oc.rows > 0 {
		p.RowCount = pgtype.Int4{Int32: int32(oc.rows), Valid: true}
	}
	p.Bytes = pgtype.Int4{Int32: int32(oc.bytes), Valid: true}
	p.Ms = pgtype.Int4{Int32: int32(oc.ms), Valid: true}
	if _, err := q.FinishDbRequest(fctx, p); err != nil {
		return err
	}
	// The panel waits on this for every ending, with or without a result.
	if _, err := tx.Exec(fctx, "SELECT pg_notify('db_results', $1)", req.ID.String()); err != nil {
		return err
	}
	return tx.Commit(fctx)
}

// audit appends the outcome of a write: kind and counts, never SQL.
func (h *Handler) audit(ctx context.Context, job db.Job, req db.DbRequest, row db.Database, oc outcome) {
	meta, _ := json.Marshal(map[string]any{
		"request_id": req.ID.String(), "op": req.Op, "status": oc.status, "code": oc.code,
		"rows": oc.rows, "ms": oc.ms, "database": row.Slug,
		"statements": oc.stmts, "destructive": oc.destructive,
	})
	err := h.d.Q.InsertAudit(context.WithoutCancel(ctx), db.InsertAuditParams{
		ActorID:   job.RequestedBy,
		ProjectID: job.ProjectID,
		Action:    "database.write",
		Target:    pgtype.Text{String: req.DatabaseID.String(), Valid: true},
		Metadata:  meta,
	})
	if err != nil {
		h.d.Log.Warn("db write audit failed", "request_id", req.ID)
	}
}
