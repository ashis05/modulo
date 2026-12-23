// Package queue is the agent's job loop: it claims jobs from the jobs table
// with FOR UPDATE SKIP LOCKED, runs them through a dispatcher keyed by job
// type, heartbeats them, reaps jobs whose agent died, and retries failures
// with a jittered exponential back-off.
package queue

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Handler runs one job. A nil return marks the job succeeded. A returned
// error retries the job with a back-off until max_attempts, unless it is
// wrapped with Permanent. A handled result (a build that fails because the
// Dockerfile is bad) is not an error: record it and return nil.
//
// A handler must stop promptly when ctx is cancelled (shutdown or a lost
// heartbeat) and return ctx.Err().
type Handler func(ctx context.Context, job db.Job) error

// Handlers is the dispatcher: job type to handler.
type Handlers map[string]Handler

type permanentError struct{ err error }

func (p permanentError) Error() string { return p.err.Error() }
func (p permanentError) Unwrap() error { return p.err }

// Permanent marks err as not worth retrying.
func Permanent(err error) error { return permanentError{err: err} }

// IsPermanent reports whether err was wrapped with Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// Options tune the loop. Zero fields take the production defaults.
type Options struct {
	AgentID       string
	Version       string
	MaxBuilds     int           // build and prune slots (default 1)
	Poll          time.Duration // fallback poll (default 5 s)
	Heartbeat     time.Duration // job and agent heartbeat (default 10 s)
	Reap          time.Duration // reaper interval (default 30 s)
	StaleAfter    time.Duration // heartbeat age that counts as lost (default 2 min)
	ShutdownGrace time.Duration // how long short jobs get on shutdown (default 30 s)
	Backoff       Backoff
	Rand          func() float64 // jitter source in [0, 1)
}

func (o *Options) defaults() {
	if o.MaxBuilds < 1 {
		o.MaxBuilds = 1
	}
	if o.Poll <= 0 {
		o.Poll = 5 * time.Second
	}
	if o.Heartbeat <= 0 {
		o.Heartbeat = 10 * time.Second
	}
	if o.Reap <= 0 {
		o.Reap = 30 * time.Second
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = 2 * time.Minute
	}
	if o.ShutdownGrace <= 0 {
		o.ShutdownGrace = 30 * time.Second
	}
	if o.Backoff.Base <= 0 {
		o.Backoff = DefaultBackoff
	}
	if o.Rand == nil {
		o.Rand = rand.Float64
	}
}

// slotType reports whether jobs of this type take a build slot. The prune
// job shares the slots so it never runs during a build.
func slotType(t string) bool { return t == "build" || t == "prune_build_cache" }

type runningJob struct {
	cancel context.CancelFunc
	slot   bool
}

// Worker claims and runs jobs.
type Worker struct {
	pool     *pgxpool.Pool
	q        *db.Queries
	log      *slog.Logger
	handlers Handlers
	opt      Options

	slots        chan struct{}
	wake         chan struct{}
	wg           sync.WaitGroup
	shuttingDown atomic.Bool
	buildsActive atomic.Int32

	mu      sync.Mutex
	running map[int64]runningJob
}

// New builds a worker. handlers must include every job type the agent runs.
func New(pool *pgxpool.Pool, log *slog.Logger, handlers Handlers, opt Options) *Worker {
	opt.defaults()
	return &Worker{
		pool: pool, q: db.New(pool), log: log, handlers: handlers, opt: opt,
		slots:   make(chan struct{}, opt.MaxBuilds),
		wake:    make(chan struct{}, 1),
		running: map[int64]runningJob{},
	}
}

// Wake asks the loop to look for work now.
func (w *Worker) Wake() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Worker) agentID() pgtype.Text { return pgtype.Text{String: w.opt.AgentID, Valid: true} }

// Run blocks until ctx is cancelled, then shuts down gracefully: it stops
// claiming, cancels running builds (their jobs go back in the queue without
// spending an attempt), lets other jobs finish for ShutdownGrace, and
// returns. It never panics.
func (w *Worker) Run(ctx context.Context) error {
	// Jobs run under their own context so shutdown can be graceful.
	base, hardCancel := context.WithCancel(context.WithoutCancel(ctx))
	defer hardCancel()

	var aux sync.WaitGroup
	aux.Add(3)
	go func() { defer aux.Done(); w.listen(ctx) }()
	go func() { defer aux.Done(); w.reaper(ctx, base) }()
	go func() { defer aux.Done(); w.agentHeartbeat(ctx, base) }()

	poll := time.NewTicker(w.opt.Poll)
	defer poll.Stop()
	w.drain(base)
loop:
	for {
		select {
		case <-ctx.Done():
			break loop
		case <-poll.C:
		case <-w.wake:
		}
		w.drain(base)
	}

	w.shuttingDown.Store(true)
	w.cancelSlotJobs()
	done := make(chan struct{})
	go func() { w.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(w.opt.ShutdownGrace):
		w.log.Warn("shutdown grace expired, cancelling running jobs")
		hardCancel()
		<-done
	}
	aux.Wait()
	return nil
}

func (w *Worker) cancelSlotJobs() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, r := range w.running {
		if r.slot {
			r.cancel()
		}
	}
}

// drain claims jobs until none is runnable.
func (w *Worker) drain(base context.Context) {
	for !w.shuttingDown.Load() {
		held := false
		select {
		case w.slots <- struct{}{}:
			held = true
		default:
		}
		job, err := w.q.ClaimJob(base, db.ClaimJobParams{AgentID: w.agentID(), SkipSlotTypes: !held})
		if err != nil {
			if held {
				<-w.slots
			}
			if !errors.Is(err, pgx.ErrNoRows) && base.Err() == nil {
				w.log.Error("claim job failed", "err", err)
			}
			return
		}
		slot := slotType(job.Type)
		if held && !slot {
			<-w.slots
			held = false
		}
		jctx, cancel := context.WithCancel(base)
		w.mu.Lock()
		w.running[job.ID] = runningJob{cancel: cancel, slot: slot}
		w.mu.Unlock()
		w.wg.Add(1)
		go w.process(base, jctx, cancel, job, held)
	}
}

func (w *Worker) process(base, jctx context.Context, cancel context.CancelFunc, job db.Job, heldSlot bool) {
	defer w.wg.Done()
	log := w.log.With("job_id", job.ID, "job_type", job.Type, "attempt", job.Attempts)
	if job.Type == "build" {
		w.buildsActive.Add(1)
		defer w.buildsActive.Add(-1)
	}
	hbStop := make(chan struct{})
	var hbDone sync.WaitGroup
	hbDone.Add(1)
	go func() { defer hbDone.Done(); w.jobHeartbeat(base, job.ID, cancel, hbStop, log) }()

	defer func() {
		close(hbStop)
		hbDone.Wait()
		cancel()
		w.mu.Lock()
		delete(w.running, job.ID)
		w.mu.Unlock()
		if heldSlot {
			<-w.slots
		}
		w.Wake()
	}()

	log.Info("job started")
	start := time.Now()
	err := w.invoke(jctx, job, log)
	w.finish(base, jctx, job, err, log)
	log.Info("job finished", "ok", err == nil, "took", time.Since(start).Round(time.Millisecond))
}

var errForbidden = errors.New("forbidden")

// invoke runs the role re-check and the handler. It never panics: a panic
// becomes an error.
func (w *Worker) invoke(ctx context.Context, job db.Job, log *slog.Logger) (err error) {
	defer func() {
		if r := recover(); r != nil {
			log.Error("job panicked", "panic", r, "stack", stack())
			err = &panicError{v: r}
		}
	}()
	if job.RequestedBy.Valid {
		ok, aerr := w.authorize(ctx, job)
		if aerr != nil {
			return aerr
		}
		if !ok {
			return errForbidden
		}
	}
	h, ok := w.handlers[job.Type]
	if !ok {
		return Permanent(errors.New("no handler for job type " + job.Type))
	}
	return h(ctx, job)
}
