// Package handler runs the logs_query and metrics_query jobs.
// It is modelled on the database browser's handler: claim the request row once,
// re-check the requester against the REAL target before reading anything, open
// the sealed input and null it at once, do the work, seal the answer to the
// request's one-off key, and finish the row with counts and a fixed code only.
//
// Nothing here logs, stores or returns log text, search text, env values or
// backend replies: the only text that leaves is inside a
// sealed body.
package handler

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
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/backend"
	"github.com/ashis05/modulo/agent/internal/obs/loki"
	"github.com/ashis05/modulo/agent/internal/obs/prom"
	"github.com/ashis05/modulo/agent/internal/obs/redactload"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// The two codes this package uses most are in contracts' fixed list.
const (
	codeInternal  = contracts.ObsErrInternal
	codeRedaction = contracts.ObsErrRedactionFailed // the values to hide could not be loaded or opened
)

// queryTimeout is the longest one request may run (the scan's own cap is 12 s;
// this covers a slow Loki call after it).
const queryTimeout = 60 * time.Second

// Handler runs the two query job types.
type Handler struct {
	d deps.Deps

	// Logs and Metrics are nil when LOKI_URL or PROMETHEUS_URL is unset.
	Logs    obs.LogStore
	Metrics obs.MetricStore
	Sealer  obs.Sealer
	// LoadRedactor loads the redactor for a target; the default is
	// redactload.ForTarget. A nil redactor with a nil error is a bug: it is refused.
	LoadRedactor func(ctx context.Context, t obs.Target) (obs.Redactor, error)

	Now    func() time.Time
	Poll   time.Duration // how often a running request is checked for a cancel (1 s)
	Limits Limits
	// RatePerMin is the per-user request limit (30), counted from obs_requests.
	RatePerMin int
	// Grace is DEPLOY_GRACE, used to pad the end of a finished deployment's window.
	Grace time.Duration

	// logsLim and metricsLim hold a slot for a whole request (redactor loading,
	// Loki or Prometheus calls, decoding, redaction). nil: no limit (tests).
	logsLim, metricsLim *limiter
	// userLogs allows one running history query per user (waiting ones do not
	// hold a shared slot or a shared waiter place). nil: no limit (tests).
	userLogs *userGate
	// Env reads a container's own values (nil: no Docker, so nothing is read).
	Env redactload.EnvReader
}

// New builds the handler from the agent's configuration. A backend whose URL is
// unset stays nil and its requests end failed with not_configured.
func New(d deps.Deps) *Handler {
	h := &Handler{
		d: d, Now: time.Now, Poll: time.Second, Limits: DefaultLimits(),
		RatePerMin: contracts.ObsRequestsPerMin, Grace: d.Config.DeployGrace,
		logsLim:    newLimiter(maxConcurrent, maxWaiters, maxWait),
		metricsLim: newLimiter(maxConcurrent, maxWaiters, maxWait),
		userLogs:   newUserGate(),
	}
	if d.Docker != nil {
		h.Env = d.Docker
	}
	var reconnect func(context.Context) error
	if d.Docker != nil {
		reconnect = backend.SelfAttach(d.Docker, d.Config.ObsSelfContainer, d.Config.MonitoringNetwork)
	}
	if d.Config.LokiURL != "" {
		if c, err := loki.New(d.Config.LokiURL, loki.Options{Reconnect: reconnect}); err == nil {
			h.Logs = c
		} else if d.Log != nil {
			d.Log.Error("observability: LOKI_URL is not usable")
		}
	}
	if d.Config.PrometheusURL != "" {
		if c, err := prom.New(d.Config.PrometheusURL, prom.Options{Reconnect: reconnect}); err == nil {
			h.Metrics = c
		} else if d.Log != nil {
			d.Log.Error("observability: PROMETHEUS_URL is not usable")
		}
	}
	if d.Secrets != nil {
		h.Sealer = obs.KeySealer{Svc: d.Secrets}
	}
	h.LoadRedactor = func(ctx context.Context, t obs.Target) (obs.Redactor, error) {
		r, err := redactload.ForTarget(ctx, d, t)
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	return h
}

// LogsQuery handles a logs_query job.
func (h *Handler) LogsQuery(ctx context.Context, job db.Job) error {
	return h.handle(ctx, job, contracts.ObsKindLogs)
}

// MetricsQuery handles a metrics_query job.
func (h *Handler) MetricsQuery(ctx context.Context, job db.Job) error {
	return h.handle(ctx, job, contracts.ObsKindMetrics)
}

// outcome is how a request ended: a fixed code, counts, and (for done) the
// plaintext body to seal. Never text from a log, a query or a backend.
type outcome struct {
	status string // done | failed | cancelled | refused | ended
	code   string
	rows   int
	body   []byte // JSON; sealed to the request's key by finish
	ms     int
}

func refused(code string) outcome { return outcome{status: obs.StatusRefused, code: code} }
func failed(code string) outcome  { return outcome{status: obs.StatusFailed, code: code} }

func (h *Handler) handle(ctx context.Context, job db.Job, kind contracts.ObsKind) error {
	var p contracts.ObsRequestPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(errors.New("obs request payload is not valid"))
	}
	id, err := uuid.Parse(p.RequestID)
	if err != nil {
		return queue.Permanent(errors.New("obs request id is not valid"))
	}
	// The atomic claim: queued to running exactly once. A duplicate delivery, a
	// cancelled or expired request never runs twice.
	req, err := h.d.Q.ClaimObsRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return h.notClaimed(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("claim obs request: %w", err) // nothing ran: the queue may retry
	}
	start := h.Now()
	var resultKey []byte
	oc := h.run(ctx, job, kind, req, &resultKey)
	if oc.status == "" { // the agent is shutting down mid-request
		oc = outcome{status: obs.StatusEnded, code: contracts.ObsErrAgentRestart}
	}
	oc.ms = int(h.Now().Sub(start) / time.Millisecond)
	if err := h.finish(ctx, req, oc, resultKey); err != nil {
		h.d.Log.Error("obs request could not be recorded", "request_id", id)
		return queue.Permanent(errors.New("obs request outcome could not be recorded"))
	}
	h.d.Log.Info("obs request", "request_id", id, "kind", kind, "status", oc.status, "code", oc.code, "ms", oc.ms)
	return nil
}

// notClaimed handles a request that is not queued. Running means a crashed
// attempt or a duplicate delivery: it is failed, never rerun. Anything else is
// already finished.
func (h *Handler) notClaimed(ctx context.Context, id uuid.UUID) error {
	r, err := h.d.Q.GetObsRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // the target was deleted
	}
	if err != nil {
		return fmt.Errorf("read obs request: %w", err)
	}
	if r.Status != string(contracts.ObsRequestRunning) {
		return nil
	}
	if _, err := h.d.Q.FinishObsRequest(ctx, db.FinishObsRequestParams{
		Status: obs.StatusFailed, ErrorCode: pgtype.Text{String: contracts.ObsErrInterrupted, Valid: true}, ID: id,
	}); err != nil {
		return fmt.Errorf("fail interrupted obs request: %w", err)
	}
	h.d.Log.Warn("obs request was interrupted, not run again", "request_id", id)
	return nil
}

// run does everything between the claim and the outcome.
func (h *Handler) run(ctx context.Context, job db.Job, kind contracts.ObsKind, req db.ObsRequest, resultKey *[]byte) outcome {
	// 1. The request must be what the job says it is.
	if req.Kind != string(kind) || job.Type != string(kind.JobType()) {
		return refused(contracts.ObsErrBadRequest)
	}
	if req.CancelRequested {
		return outcome{status: obs.StatusCancelled}
	}
	// 2. The requester: the row's user, the job's requester and project must agree.
	if !req.UserID.Valid || !job.RequestedBy.Valid || req.UserID.UUID != job.RequestedBy.UUID {
		return refused(contracts.ObsErrForbidden)
	}
	if !job.ProjectID.Valid || job.ProjectID.UUID != req.ProjectID {
		return refused(contracts.ObsErrForbidden)
	}
	// 3. The REAL target, from the row's own columns (exactly one is set by a CHECK).
	isDB := req.DatabaseID.Valid
	if isDB == req.AppID.Valid {
		return refused(contracts.ObsErrBadRequest)
	}
	t := obs.Target{ProjectID: req.ProjectID, Kind: contracts.ObsTargetApp}
	if isDB {
		t.Kind, t.ID = contracts.ObsTargetDatabase, req.DatabaseID.UUID
	} else {
		t.ID = req.AppID.UUID
	}
	// 4. Sign-in and role, with the action of the real target, before anything is read.
	action, ok := authz.ObsAction(job.Type, isDB)
	if !ok || !h.allowed(ctx, req, action) {
		return refused(contracts.ObsErrForbidden)
	}
	// 5. The target belongs to the project (the foreign key says so; this reads it).
	if !h.targetBelongs(ctx, t) {
		return refused(contracts.ObsErrForbidden)
	}
	// 6. The per-user rate.
	if h.RatePerMin > 0 {
		n, err := h.d.Q.CountObsRequestsSince(ctx, db.CountObsRequestsSinceParams{
			UserID: req.UserID, Since: h.Now().Add(-time.Minute),
		})
		if err != nil {
			return failed(codeInternal)
		}
		if int(n) > h.RatePerMin {
			return refused(contracts.ObsErrBusy)
		}
	}
	// 7. Open the input and clear it at once: the sealed copy is not needed again.
	in, ok := h.openInput(ctx, req)
	if !ok {
		return failed(contracts.ObsErrBadRequest)
	}
	key, err := base64.StdEncoding.DecodeString(in.ResultKey)
	if err != nil || len(key) != 32 {
		return failed(contracts.ObsErrBadRequest) // no key, no result
	}
	*resultKey = key

	runCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	stop := h.pollCancel(runCtx, req.ID, cancel)
	defer stop()

	var oc outcome
	switch kind {
	case contracts.ObsKindLogs:
		oc = h.guardedLogs(runCtx, req.UserID.UUID, func() outcome { return h.runLogs(runCtx, t, in) })
	case contracts.ObsKindMetrics:
		oc = h.guarded(runCtx, h.metricsLim, func() outcome { return h.runMetrics(runCtx, t, in) })
	default:
		return refused(contracts.ObsErrBadRequest)
	}
	// Why did a context end the work? Whatever the work reported, an ended context
	// decides: shutdown ends the request, a deadline is a timeout, a cancel discards the answer.
	if runCtx.Err() != nil {
		switch {
		case ctx.Err() != nil:
			return outcome{} // shutting down
		case errors.Is(runCtx.Err(), context.DeadlineExceeded):
			return failed(contracts.ObsErrTimeout)
		default:
			return outcome{status: obs.StatusCancelled} // the panel cancelled
		}
	}
	return oc
}

// guardedLogs runs a history query: first the user's own turn (one running query
// per user), then a shared slot. The wait for the turn costs the shared limiter
// nothing.
func (h *Handler) guardedLogs(ctx context.Context, user uuid.UUID, work func() outcome) outcome {
	release, ok := h.userLogs.acquire(ctx, user)
	if !ok {
		return refused(contracts.ObsErrBusy)
	}
	defer release()
	return h.guarded(ctx, h.logsLim, work)
}

// guarded runs work holding one slot of lim for its whole length. No slot in
// time is "busy" (the same code as the per-user rate limit): the panel shows it
// and the user tries again.
func (h *Handler) guarded(ctx context.Context, lim *limiter, work func() outcome) outcome {
	release, ok := lim.acquire(ctx)
	if !ok {
		return refused(contracts.ObsErrBusy)
	}
	defer release()
	return work()
}

// allowed re-checks that the requester still passes the sign-in gate and has the
// role the real target needs. A failed check is a refusal, never a pass.
func (h *Handler) allowed(ctx context.Context, req db.ObsRequest, action string) bool {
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

func (h *Handler) targetBelongs(ctx context.Context, t obs.Target) bool {
	if t.IsDatabase() {
		row, err := h.d.Q.GetObsDatabaseTarget(ctx, db.GetObsDatabaseTargetParams{ID: t.ID, ProjectID: t.ProjectID})
		return err == nil && row.ProjectID == t.ProjectID
	}
	app, err := h.d.Q.GetApp(ctx, t.ID)
	return err == nil && app.ProjectID == t.ProjectID
}

func (h *Handler) openInput(ctx context.Context, req db.ObsRequest) (contracts.ObsRequestInput, bool) {
	var in contracts.ObsRequestInput
	if len(req.SealedInput) == 0 || h.Sealer == nil {
		_ = h.d.Q.NullObsRequestInput(ctx, req.ID)
		return in, false
	}
	plain, err := h.Sealer.OpenInput(req.SealedInput, req.KeyID.String)
	_ = h.d.Q.NullObsRequestInput(ctx, req.ID)
	if err != nil {
		return in, false
	}
	dec := json.NewDecoder(strings.NewReader(string(plain)))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		return in, false
	}
	return in, true
}

// pollCancel checks the row once a second while the request runs.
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
				c, err := h.d.Q.GetObsRequestCancel(ctx, id)
				if err == nil && c.CancelRequested {
					cancel()
					return
				}
			}
		}
	}()
	return func() { close(done) }
}

// finish seals the body to the request's key and, in one transaction, stores the
// result, finishes the row and notifies the panel (the id only).
func (h *Handler) finish(ctx context.Context, req db.ObsRequest, oc outcome, resultKey []byte) error {
	var sealed []byte
	if oc.status == obs.StatusDone {
		if len(oc.body) > contracts.ObsResultMaxBytes {
			oc = failed(contracts.ObsErrTooLarge)
		} else if h.Sealer == nil || len(resultKey) != 32 {
			oc = failed(codeInternal)
		} else if b, err := h.Sealer.SealTo(resultKey, oc.body); err != nil {
			oc = failed(codeInternal)
		} else if len(b) > contracts.ObsResultMaxBytes {
			// The panel refuses a sealed body over 1 MiB (resultkeys.ts): the scan
			// leaves room for the seal, so this is a safety net, never a normal end.
			oc = failed(contracts.ObsErrTooLarge)
		} else {
			sealed = b
		}
	}
	if (oc.status == obs.StatusFailed || oc.status == obs.StatusRefused) && oc.code == "" {
		oc.code = codeInternal // a failed or refused request always has a code
	}
	// Finish with a context that survives a shutdown for a moment: the request
	// must not stay "running" after the work has ended.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := h.d.Pool.Begin(fctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(fctx)
	q := h.d.Q.WithTx(tx)
	if sealed != nil {
		if err := q.InsertObsResult(fctx, db.InsertObsResultParams{
			RequestID: req.ID, Seq: 0, SealedBody: sealed, TtlSeconds: contracts.ObsQueryTTLSecs,
		}); err != nil {
			return err
		}
	}
	p := db.FinishObsRequestParams{Status: oc.status, ID: req.ID}
	if oc.code != "" {
		p.ErrorCode = pgtype.Text{String: oc.code, Valid: true}
	}
	if oc.status == obs.StatusDone {
		p.RowCount = pgtype.Int4{Int32: int32(oc.rows), Valid: true}
		p.Bytes = pgtype.Int4{Int32: int32(len(sealed)), Valid: true}
	}
	p.Ms = pgtype.Int4{Int32: int32(oc.ms), Valid: true}
	n, err := q.FinishObsRequest(fctx, p)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil // someone else ended it (a duplicate delivery): drop this answer
	}
	// The panel waits on this for every ending, with or without a result.
	if _, err := tx.Exec(fctx, "SELECT pg_notify('obs_results', $1)", req.ID.String()); err != nil {
		return err
	}
	return tx.Commit(fctx)
}

// backendCode turns a backend error into one of the fixed codes.
func backendCode(err error) string {
	switch c := backend.Code(err); c {
	case contracts.ObsErrBackendUnavailable, contracts.ObsErrTooLarge, contracts.ObsErrBusy, contracts.ObsErrTimeout:
		return c
	}
	return contracts.ObsErrBackendUnavailable
}
