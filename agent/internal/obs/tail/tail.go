// Package tail runs the logs_tail job: a live, sealed log
// tail of one app or managed database, read straight from Docker.
//
// How a tail runs relative to the job queue. The queue has no lanes: only build
// jobs take the build slot, every other job type runs in its own goroutine with a
// heartbeat, and shutdown waits up to 30 s for such jobs. A tail lives up to 30
// minutes, so it must not be a job that runs that long: it would be kept alive by
// the job heartbeat (a stuck tail would never be reclaimed by the lease), delay
// every shutdown by the grace period and be re-run by the queue after a crash.
// So the job only VALIDATES and STARTS a tracked goroutine, then completes at
// once. The goroutine belongs to a Manager: at most MaxTails run at the same time
// (a request beyond that is refused), each ends by itself (cancelled, 30 minutes,
// the browser gone, access lost, target deleted) and all end when the agent shuts
// down. After a crash nothing is requeued: the request stays "running" until the
// sweeper (which marks running requests ended with agent_restart at start).
//
// What a tail never does: block the Docker reader on the database or the
// browser (a fixed ring of 300 lines drops the oldest), send a line that is not
// redacted whole, log a line, a value or a key, or follow a container named by
// the request (the container always comes from the database rows).
package tail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ashis05/modulo/agent/internal/authz"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/obs/redactload"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

// Options are the tail's numbers. A zero field takes the production value.
type Options struct {
	Flush          time.Duration // a batch is written at least this often (250 ms)
	MinGap         time.Duration // and never sooner than this after the last one (250 ms: 4 batches a second)
	BatchLines     int           // lines in one batch (50)
	RateLines      int           // raw lines a tail takes in per second (200 = 4 batches of 50)
	RateBurst      int           // ... with this burst (the ring: 300)
	RateBytes      int           // raw bytes a tail takes in per second (64 KiB)
	RateBytesBurst int           // ... with this burst (256 KiB: one whole joined line)
	BufLines       int           // the ring (300)
	MaxResultRows  int           // result rows kept per tail (200)
	Poll           time.Duration // container, request and access checks (1 s)
	Recheck        time.Duration // sign-in and role re-check (1 minute)
	SwapWait       time.Duration // how long to wait for a container to (re)appear (30 s)
	MaxAge         time.Duration // a tail's lifetime (30 minutes)
	Stale          time.Duration // the browser stopped bumping last_seen_at (30 s)
	MaxTails       int           // tails at the same time in this agent (10)
	FirstLines     int           // lines read back when a tail starts (100)
}

func (o *Options) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	setN := func(n *int, v int) {
		if *n <= 0 {
			*n = v
		}
	}
	set(&o.Flush, 250*time.Millisecond)
	set(&o.MinGap, 250*time.Millisecond)
	setN(&o.BatchLines, 50)
	setN(&o.RateLines, 200)
	setN(&o.RateBurst, 300)
	setN(&o.RateBytes, 64<<10)
	setN(&o.RateBytesBurst, 256<<10)
	setN(&o.BufLines, 300)
	setN(&o.MaxResultRows, 200)
	set(&o.Poll, time.Second)
	set(&o.Recheck, time.Minute)
	set(&o.SwapWait, 30*time.Second)
	set(&o.MaxAge, time.Duration(contracts.ObsTailMaxMinutes)*time.Minute)
	set(&o.Stale, time.Duration(contracts.ObsTailStaleSecs)*time.Second)
	setN(&o.MaxTails, contracts.ObsTailTotal)
	setN(&o.FirstLines, 100)
}

// Manager owns the running tails of this agent.
type Manager struct {
	d      deps.Deps
	Docker dockerx.Docker
	Sealer obs.Sealer
	// LoadRedactor builds the redactor for a target (default redactload.ForTarget).
	LoadRedactor func(ctx context.Context, t obs.Target) (*redact.Redactor, error)
	// LoadValues loads the values to hide again after a container swap or restart
	// (default redactload.ValuesForTarget). They are added to the tail's redactor;
	// when none is new, nothing is built.
	LoadValues func(ctx context.Context, t obs.Target) ([]string, error)
	Now        func() time.Time
	Opt        Options

	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup

	mu     sync.Mutex
	active map[uuid.UUID]struct{}
}

// New builds the manager. Its tails end when the process gets SIGTERM or SIGINT
// (the same signals the agent shuts down on), or when Close is called.
func New(d deps.Deps) *Manager {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	m := NewWithContext(ctx, stop, d)
	registry.mu.Lock()
	registry.all = append(registry.all, m)
	registry.mu.Unlock()
	return m
}

// registry holds the managers made by New (the agent has one), so main can wait
// for their tails at shutdown without a handle on the handlers.
var registry struct {
	mu  sync.Mutex
	all []*Manager
}

// WaitAll waits until every tail of every manager made by New has written its
// last batch, but at most max. It returns at once when no tail is running. The
// agent calls it after the queue has stopped and before the database pool is
// closed: a tail ends itself on SIGTERM and its last batch needs the pool.
func WaitAll(max time.Duration) bool {
	registry.mu.Lock()
	ms := append([]*Manager(nil), registry.all...)
	registry.mu.Unlock()
	done := make(chan struct{})
	go func() {
		for _, m := range ms {
			m.wg.Wait()
		}
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(max):
		return false
	}
}

// NewWithContext is New with a context the caller controls (tests).
func NewWithContext(ctx context.Context, stop context.CancelFunc, d deps.Deps) *Manager {
	m := &Manager{d: d, Docker: d.Docker, Now: time.Now, ctx: ctx, stop: stop, active: map[uuid.UUID]struct{}{}}
	if d.Secrets != nil {
		m.Sealer = obs.KeySealer{Svc: d.Secrets}
	}
	m.LoadRedactor = func(ctx context.Context, t obs.Target) (*redact.Redactor, error) {
		return redactload.ForTarget(ctx, d, t)
	}
	m.LoadValues = func(ctx context.Context, t obs.Target) ([]string, error) {
		return redactload.ValuesForTarget(ctx, d, t)
	}
	m.Opt.defaults()
	return m
}

// Close ends every tail and waits (at most 10 s) for them to write their last
// batch.
func (m *Manager) Close() {
	m.stop()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

// Running is the number of tails running now.
func (m *Manager) Running() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

// Handle is the logs_tail job handler. It claims the request, checks everything,
// starts the tail and returns: the job is finished while the tail runs on.
func (m *Manager) Handle(ctx context.Context, job db.Job) error {
	var p contracts.ObsRequestPayload
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return queue.Permanent(errors.New("obs request payload is not valid"))
	}
	id, err := uuid.Parse(p.RequestID)
	if err != nil {
		return queue.Permanent(errors.New("obs request id is not valid"))
	}
	req, err := m.d.Q.ClaimObsRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return m.notClaimed(ctx, id)
	}
	if err != nil {
		return fmt.Errorf("claim obs request: %w", err) // nothing ran: the queue may retry
	}
	s, oc := m.prepare(ctx, job, req)
	if s == nil {
		if err := m.finishRow(ctx, req.ID, oc.status, oc.code, 0, 0); err != nil {
			m.d.Log.Error("obs tail request could not be recorded", "request_id", id)
		}
		m.d.Log.Info("obs tail refused", "request_id", id, "status", oc.status, "code", oc.code)
		return nil
	}
	m.d.Log.Info("obs tail started", "request_id", id, "database", s.t.IsDatabase())
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		defer m.release(s)
		s.run()
	}()
	return nil
}

func (m *Manager) release(s *session) {
	m.mu.Lock()
	delete(m.active, s.req.ID)
	m.mu.Unlock()
}

// notClaimed handles a request that is not queued: a duplicate delivery of a tail
// that is running is failed (never run twice), anything else is already over.
func (m *Manager) notClaimed(ctx context.Context, id uuid.UUID) error {
	r, err := m.d.Q.GetObsRequest(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read obs request: %w", err)
	}
	m.mu.Lock()
	_, mine := m.active[id]
	m.mu.Unlock()
	if r.Status != string(contracts.ObsRequestRunning) || mine {
		return nil
	}
	return m.finishRow(ctx, id, obs.StatusFailed, contracts.ObsErrInterrupted, 0, 0)
}

type outcome struct{ status, code string }

func refused(code string) outcome { return outcome{obs.StatusRefused, code} }

// prepare runs every start check and returns the running session, or the outcome
// that ends the request now.
func (m *Manager) prepare(ctx context.Context, job db.Job, req db.ObsRequest) (*session, outcome) {
	if req.Kind != string(contracts.ObsKindTail) || job.Type != string(contracts.JobLogsTail) {
		return nil, refused(contracts.ObsErrBadRequest)
	}
	if req.CancelRequested {
		return nil, outcome{status: obs.StatusCancelled}
	}
	if !req.UserID.Valid || !job.RequestedBy.Valid || req.UserID.UUID != job.RequestedBy.UUID {
		return nil, refused(contracts.ObsErrForbidden)
	}
	if !job.ProjectID.Valid || job.ProjectID.UUID != req.ProjectID {
		return nil, refused(contracts.ObsErrForbidden)
	}
	isDB := req.DatabaseID.Valid
	if isDB == req.AppID.Valid {
		return nil, refused(contracts.ObsErrBadRequest)
	}
	t := obs.Target{ProjectID: req.ProjectID, Kind: contracts.ObsTargetApp}
	if isDB {
		t.Kind, t.ID = contracts.ObsTargetDatabase, req.DatabaseID.UUID
	} else {
		t.ID = req.AppID.UUID
	}
	// Sign-in and role, with the action of the REAL target (a database needs
	// database.logs), before anything is read.
	if !m.allowed(ctx, req, isDB) {
		return nil, refused(contracts.ObsErrForbidden)
	}
	if !m.targetExists(ctx, t) {
		return nil, refused(contracts.ObsErrForbidden)
	}
	if n, err := m.d.Q.CountObsRequestsSince(ctx, db.CountObsRequestsSinceParams{
		UserID: req.UserID, Since: m.Now().Add(-time.Minute),
	}); err != nil {
		return nil, outcome{obs.StatusFailed, contracts.ObsErrInternal}
	} else if int(n) > contracts.ObsRequestsPerMin {
		return nil, refused(contracts.ObsErrBusy)
	}
	in, ok := m.openInput(ctx, req)
	if !ok {
		return nil, outcome{obs.StatusFailed, contracts.ObsErrBadRequest}
	}
	key, err := base64.StdEncoding.DecodeString(in.ResultKey)
	if err != nil || len(key) != 32 {
		return nil, outcome{obs.StatusFailed, contracts.ObsErrBadRequest}
	}
	if m.Docker == nil || m.Sealer == nil || m.LoadRedactor == nil {
		return nil, outcome{obs.StatusFailed, contracts.ObsErrInternal}
	}
	// The values to hide are known before the first line is read.
	red, err := m.LoadRedactor(ctx, t)
	if err != nil || red == nil {
		return nil, outcome{obs.StatusFailed, contracts.ObsErrRedactionFailed}
	}
	// The in-process cap (the database trigger caps the open requests, this one
	// bounds this agent's memory whatever the table says).
	m.mu.Lock()
	if len(m.active) >= m.Opt.MaxTails {
		m.mu.Unlock()
		return nil, refused(contracts.ObsErrTailLimit)
	}
	m.active[req.ID] = struct{}{}
	m.mu.Unlock()

	sctx, cancel := context.WithCancel(m.ctx)
	return &session{
		m: m, req: req, t: t, isDB: isDB, key: key, red: red, ctx: sctx, cancel: cancel,
		ring:      newRing(m.Opt.BufLines, m.Opt.BatchLines),
		gate:      newGate(m.Now, m.Opt.RateLines, m.Opt.RateBurst, m.Opt.RateBytes, m.Opt.RateBytesBurst),
		lineCount: map[int]int{}, start: m.Now(), lastRecheck: m.Now(),
	}, outcome{}
}

// allowed re-checks that the requester still passes the sign-in gate and has the
// role the real target needs. A failed check is a refusal, never a pass.
func (m *Manager) allowed(ctx context.Context, req db.ObsRequest, isDB bool) bool {
	action, ok := authz.ObsAction(string(contracts.JobLogsTail), isDB)
	if !ok || !req.UserID.Valid {
		return false
	}
	if access, err := authz.CheckSignIn(ctx, m.d.Q, req.UserID.UUID); err != nil || access != authz.AccessAllowed {
		return false
	}
	isAdmin, err := m.d.Q.IsPlatformAdmin(ctx, req.UserID.UUID)
	if err != nil {
		return false
	}
	role := ""
	if r, err := m.d.Q.GetMembershipRole(ctx, db.GetMembershipRoleParams{ProjectID: req.ProjectID, UserID: req.UserID.UUID}); err == nil {
		role = r.Role
	}
	return authz.Allowed(role, isAdmin, action)
}

func (m *Manager) targetExists(ctx context.Context, t obs.Target) bool {
	if t.IsDatabase() {
		row, err := m.d.Q.GetObsDatabaseTarget(ctx, db.GetObsDatabaseTargetParams{ID: t.ID, ProjectID: t.ProjectID})
		return err == nil && row.ProjectID == t.ProjectID
	}
	app, err := m.d.Q.GetApp(ctx, t.ID)
	return err == nil && app.ProjectID == t.ProjectID
}

func (m *Manager) openInput(ctx context.Context, req db.ObsRequest) (contracts.ObsRequestInput, bool) {
	var in contracts.ObsRequestInput
	if len(req.SealedInput) == 0 || m.Sealer == nil {
		_ = m.d.Q.NullObsRequestInput(ctx, req.ID)
		return in, false
	}
	plain, err := m.Sealer.OpenInput(req.SealedInput, req.KeyID.String)
	_ = m.d.Q.NullObsRequestInput(ctx, req.ID)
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

// finishRow ends a request row (status and fixed code) and wakes the panel (the
// id only). A row that is already over (or gone) is left alone.
func (m *Manager) finishRow(ctx context.Context, id uuid.UUID, status, code string, rows int, ms int) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	tx, err := m.d.Pool.Begin(fctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(fctx)
	p := db.FinishObsRequestParams{Status: status, ID: id}
	if code != "" {
		p.ErrorCode = pgtype.Text{String: code, Valid: true}
	}
	if status == obs.StatusEnded || status == obs.StatusCancelled {
		p.RowCount = pgtype.Int4{Int32: int32(rows), Valid: true}
		p.Ms = pgtype.Int4{Int32: int32(ms), Valid: true}
	}
	n, err := m.d.Q.WithTx(tx).FinishObsRequest(fctx, p)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if _, err := tx.Exec(fctx, "SELECT pg_notify('obs_results', $1)", id.String()); err != nil {
		return err
	}
	return tx.Commit(fctx)
}
