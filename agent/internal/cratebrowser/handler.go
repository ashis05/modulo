package cratebrowser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// Codes this package adds to contracts' fixed list (crate_requests.error_code allows [a-z_]{3,24}).
const (
	codeInternal  = "internal"
	codeCancelled = "cancelled"
)

// Uploader is the quota pre-check of cratemgr.Service.
type Uploader interface {
	UploadFits(ctx context.Context, crateID uuid.UUID, size int64) error
	PartAllowed(ctx context.Context, crateID uuid.UUID) error
}

// Handler runs crate_read and crate_write jobs.
type Handler struct {
	d      deps.Deps
	lim    *limiter
	Crates Uploader
	// S3URL is where the agent reaches Garage (GARAGE_S3_URL).
	S3URL string
	// PublicHost returns the hostname presigned URLs are signed for, from the platform's
	// base domain (s3.<base>). Tests may replace it.
	PublicHost func(baseDomain string) string
	// Poll is how often a running request is checked for a cancel (1 s).
	Poll time.Duration
	Now  func() time.Time

	transport *http.Transport
}

var sharedLimiter = newLimiter(maxActive, maxPerCrate, maxWait)

// New returns the handler. The limiter is shared by every Handler.
func New(d deps.Deps, crates Uploader) *Handler {
	t, err := minio.DefaultTransport(false)
	if err != nil || t == nil {
		t = http.DefaultTransport.(*http.Transport).Clone()
	}
	t.ResponseHeaderTimeout = 30 * time.Second
	return &Handler{
		d: d, lim: sharedLimiter, Crates: crates, S3URL: d.Config.GarageS3URL,
		PublicHost: func(base string) string { return contracts.CrateHostLabel + "." + base },
		Poll:       time.Second, Now: time.Now, transport: t,
	}
}

// Read handles a crate_read job (action crate.browse).
func (h *Handler) Read(ctx context.Context, job db.Job) error { return h.handle(ctx, job, "read") }

// Write handles a crate_write job (action crate.upload; delete also crate.delete_object).
func (h *Handler) Write(ctx context.Context, job db.Job) error { return h.handle(ctx, job, "write") }

// outcome is how a request ended. Only fixed codes and counts: never keys, URLs or text.
type outcome struct {
	status string // done | failed | cancelled | refused
	code   string
	count  int
	bytes  int64
	ms     int
	body   *contracts.CrateResultBody
}

func refused(code string) outcome { return outcome{status: "refused", code: code} }
func failed(code string) outcome  { return outcome{status: "failed", code: code} }

func (h *Handler) handle(ctx context.Context, job db.Job, jobMode string) error {
	var p contracts.CrateRequestPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(errors.New("crate request payload is not valid"))
	}
	id, err := uuid.Parse(p.RequestID)
	if err != nil {
		return queue.Permanent(errors.New("crate request id is not valid"))
	}
	// The atomic claim. A row that is not queued is never run again: a retried
	// write would be a double write.
	req, err := h.d.Q.ClaimCrateRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return h.notClaimed(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("claim crate request: %w", err) // nothing ran: the queue may retry
	}
	var resultKey []byte
	start := time.Now()
	oc := h.run(ctx, job, jobMode, req, &resultKey)
	if oc.status == "" { // the agent is shutting down mid-run: leave the row running
		return ctx.Err()
	}
	if oc.ms == 0 {
		oc.ms = int(time.Since(start).Milliseconds())
	}
	if err := h.finish(ctx, req, oc, resultKey); err != nil {
		h.d.Log.Error("crate request could not be recorded", "request_id", id)
		return queue.Permanent(errors.New("crate request outcome could not be recorded"))
	}
	// The log says what happened to the request, never to which object.
	h.d.Log.Info("crate request", "request_id", id, "op", req.Op, "crate_id", req.BucketID,
		"status", oc.status, "code", oc.code, "count", oc.count, "bytes", oc.bytes, "ms", oc.ms)
	return nil
}

// notClaimed handles a request that is not queued: running means a crashed attempt
// (fail it, never rerun), anything else is already finished.
func (h *Handler) notClaimed(ctx context.Context, id uuid.UUID) error {
	r, err := h.d.Q.GetCrateRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the crate was deleted
	}
	if err != nil {
		return fmt.Errorf("read crate request: %w", err)
	}
	if r.Status != "running" {
		return nil
	}
	if _, err := h.d.Q.FinishCrateRequest(ctx, db.FinishCrateRequestParams{
		Status: "failed", ErrorCode: pgtype.Text{String: contracts.CrateErrInterrupted, Valid: true}, ID: id,
	}); err != nil {
		return fmt.Errorf("fail interrupted crate request: %w", err)
	}
	if _, err := h.d.Pool.Exec(ctx, "SELECT pg_notify('crate_results', $1)", id.String()); err != nil {
		h.d.Log.Warn("crate request notify failed", "request_id", id)
	}
	h.d.Log.Warn("crate request was interrupted, not run again", "request_id", id, "op", r.Op)
	return nil
}

// neededActions is every action the requester must hold for an op. A delete
// needs crate.delete_object as well as the write floor crate.upload.
func neededActions(op contracts.CrateOp) []string {
	switch {
	case op == contracts.CrateOpDelete:
		return []string{"crate.upload", "crate.delete_object"}
	case op.IsWrite():
		return []string{"crate.upload"}
	}
	return []string{"crate.browse"}
}

func (h *Handler) run(ctx context.Context, job db.Job, jobMode string, req db.CrateRequest, resultKey *[]byte) outcome {
	if req.Mode != jobMode {
		return refused(contracts.CrateErrRefused)
	}
	if !req.UserID.Valid || !job.RequestedBy.Valid || req.UserID.UUID != job.RequestedBy.UUID {
		return refused(contracts.CrateErrForbidden)
	}
	if !job.ProjectID.Valid || job.ProjectID.UUID != req.ProjectID {
		return refused(contracts.CrateErrForbidden)
	}
	// The row's op is the one the panel stored; the job type is checked against its mode.
	op := contracts.CrateOp(req.Op)
	if op.IsWrite() != (jobMode == "write") {
		return refused(contracts.CrateErrRefused)
	}
	if !h.allowed(ctx, req, neededActions(op)) {
		return refused(contracts.CrateErrForbidden)
	}
	crate, err := h.d.Q.GetBucket(ctx, req.BucketID)
	if err != nil || crate.ProjectID != req.ProjectID {
		return failed(contracts.CrateErrBadRequest)
	}
	// Open the input and clear it at once: the sealed copy is not needed again.
	in, ok := h.openInput(ctx, req)
	if !ok {
		return failed(contracts.CrateErrBadRequest)
	}
	key, err := base64.StdEncoding.DecodeString(in.ResultKey)
	if err != nil || len(key) != 32 {
		return failed(contracts.CrateErrBadRequest) // no key, no result
	}
	*resultKey = key
	if string(in.Op) != req.Op {
		return failed(contracts.CrateErrBadRequest)
	}
	if crate.Status != string(contracts.CrateReady) || len(crate.SealedBrowseSecret) == 0 ||
		!crate.S3Name.Valid || !crate.GarageKeyID.Valid {
		return refused(contracts.CrateErrNotReady)
	}
	if h.d.Secrets == nil || h.S3URL == "" || h.Crates == nil {
		return failed(contracts.CrateErrGarageUnavailable)
	}
	rel, ok := h.lim.acquire(ctx, crate.ID)
	if !ok {
		if ctx.Err() != nil {
			return outcome{}
		}
		return refused(contracts.CrateErrBusy)
	}
	defer rel()

	sess, code := h.session(ctx, crate)
	if code != "" {
		return failed(code)
	}

	runCtx, cancel := context.WithTimeout(ctx, deadlineFor(op))
	defer cancel()
	stopPoll := h.pollCancel(runCtx, req.ID, cancel)
	defer stopPoll()

	r := sess.run(runCtx, in)
	switch {
	case ctx.Err() != nil:
		return outcome{} // shutting down
	case runCtx.Err() != nil && r.code != "" && r.code != contracts.CrateErrNeedsConfirm:
		// Cancelled by the panel or out of time. A write may have partly happened.
		if cancelled(runCtx, ctx) && !op.IsWrite() {
			return outcome{status: "cancelled", code: codeCancelled}
		}
		code := contracts.CrateErrTimeout
		if op.IsWrite() {
			code = contracts.CrateErrInterrupted
		}
		return failed(code)
	case r.code != "":
		oc := outcome{status: statusOf(r.code), code: r.code, count: r.count, bytes: r.bytes, body: r.body}
		return oc
	}
	return outcome{status: "done", count: r.count, bytes: r.bytes, body: r.body}
}

// cancelled reports whether the run ended because of the panel's cancel (not a deadline).
func cancelled(runCtx, parent context.Context) bool {
	return errors.Is(runCtx.Err(), context.Canceled) && parent.Err() == nil
}

// statusOf: a request the agent turned down is "refused"; the rest are "failed".
func statusOf(code string) string {
	switch code {
	case contracts.CrateErrForbidden, contracts.CrateErrRefused, contracts.CrateErrNeedsConfirm,
		contracts.CrateErrBusy, contracts.CrateErrNotReady, contracts.CrateErrQuotaExceeded,
		contracts.CrateErrBadKey, contracts.CrateErrBadRequest, contracts.CrateErrNoPreview,
		contracts.CrateErrTooLarge, contracts.CrateErrNotFound:
		return "refused"
	}
	return "failed"
}

func deadlineFor(op contracts.CrateOp) time.Duration {
	if op == contracts.CrateOpDelete {
		return 5 * time.Minute
	}
	return 30 * time.Second
}

// session opens the crate's browse key and builds the two S3 clients.
func (h *Handler) session(ctx context.Context, crate db.Bucket) (*session, string) {
	secret, err := h.d.Secrets.OpenSealed(crate.SealedBrowseSecret, crate.KeyID.String)
	if err != nil {
		return nil, contracts.CrateErrGarageUnavailable
	}
	u, err := url.Parse(h.S3URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, contracts.CrateErrGarageUnavailable
	}
	creds := credentials.NewStaticV4(crate.GarageKeyID.String, secret.Value(), "")
	c, err := minio.New(u.Host, &minio.Options{
		Creds: creds, Secure: u.Scheme == "https", Region: contracts.CrateRegion,
		BucketLookup: minio.BucketLookupPath, Transport: h.transport,
	})
	if err != nil {
		return nil, contracts.CrateErrGarageUnavailable
	}
	base, err := h.d.Q.GetPlatformBaseDomain(ctx)
	if err != nil || base == "" {
		return nil, contracts.CrateErrGarageUnavailable
	}
	// The second client never connects: with an explicit region Presign is offline.
	pre, err := minio.New(h.PublicHost(base), &minio.Options{
		Creds: creds, Secure: true, Region: contracts.CrateRegion, BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		return nil, contracts.CrateErrGarageUnavailable
	}
	now := h.Now
	if now == nil {
		now = time.Now
	}
	return &session{h: h, crateID: crate.ID, bucket: crate.S3Name.String, c: c, core: minio.Core{Client: c}, pre: pre, now: now}, ""
}

// allowed re-checks that the requester still passes the sign-in gate and holds every
// action. A failed check is a refusal, never a pass.
func (h *Handler) allowed(ctx context.Context, req db.CrateRequest, actions []string) bool {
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
	for _, a := range actions {
		if !authz.Allowed(role, isAdmin, a) {
			return false
		}
	}
	return true
}

func (h *Handler) openInput(ctx context.Context, req db.CrateRequest) (contracts.CrateRequestInput, bool) {
	var in contracts.CrateRequestInput
	if len(req.SealedInput) == 0 || h.d.Secrets == nil {
		return in, false
	}
	sec, err := h.d.Secrets.OpenSealed(req.SealedInput, req.KeyID.String)
	_ = h.d.Q.NullCrateRequestInput(ctx, req.ID)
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

// pollCancel checks the row once a second while the S3 calls run.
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
				c, err := h.d.Q.GetCrateRequestCancel(ctx, id)
				if err == nil && c.CancelRequested {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

var codeRe = regexp.MustCompile(`^[a-z_]{3,24}$`)

// finish seals the body to the request's key and, in one transaction, stores the result,
// finishes the row and notifies the panel (the request id only).
func (h *Handler) finish(ctx context.Context, req db.CrateRequest, oc outcome, resultKey []byte) error {
	var sealed []byte
	if oc.body != nil && len(resultKey) == 32 {
		b, err := json.Marshal(oc.body)
		if err != nil {
			return fmt.Errorf("encode result: %w", err)
		}
		if len(b) > contracts.CrateResultMaxBytes {
			oc.status, oc.code, oc.body = "failed", contracts.CrateErrTooLarge, nil
		} else if sealed, err = secrets.Seal(resultKey, b); err != nil {
			return fmt.Errorf("seal result: %w", err)
		}
	}
	// A result that carries an error code is a refusal on the panel; it needs a request
	// code of the same kind.
	if (oc.status == "failed" || oc.status == "refused") && !codeRe.MatchString(oc.code) {
		oc.code = codeInternal
	}
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := h.d.Pool.Begin(fctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(fctx)
	q := h.d.Q.WithTx(tx)
	if sealed != nil {
		if err := q.InsertCrateResult(fctx, db.InsertCrateResultParams{RequestID: req.ID, SealedBody: sealed}); err != nil {
			return err
		}
	}
	p := db.FinishCrateRequestParams{Status: oc.status, ID: req.ID}
	if oc.code != "" {
		p.ErrorCode = pgtype.Text{String: oc.code, Valid: true}
	}
	if oc.status == "done" || oc.count > 0 {
		p.RowCount = pgtype.Int4{Int32: int32(oc.count), Valid: true}
	}
	p.Bytes = pgtype.Int8{Int64: oc.bytes, Valid: true}
	p.Ms = pgtype.Int4{Int32: int32(oc.ms), Valid: true}
	if _, err := q.FinishCrateRequest(fctx, p); err != nil {
		return err
	}
	// The panel waits on this for every ending, with or without a result.
	if _, err := tx.Exec(fctx, "SELECT pg_notify('crate_results', $1)", req.ID.String()); err != nil {
		return err
	}
	return tx.Commit(fctx)
}
