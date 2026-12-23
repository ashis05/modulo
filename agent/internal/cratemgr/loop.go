package cratemgr

import (
	"context"
	"time"

	"github.com/ashis05/modulo/agent/internal/deps"
)

// How often the agent runs its own passes (the crate_usage and crate_reconcile job
// types do the same work when something queues them).
const (
	UsageEvery     = 2 * time.Minute
	ReconcileEvery = 10 * time.Minute
)

// Start runs the layout bootstrap, then a reconcile at once and then both passes on
// their timers, until ctx ends. With crates off (no GARAGE_ADMIN_URL or token) it logs
// one line and returns; nothing else in the agent depends on Garage.
func Start(ctx context.Context, d deps.Deps) {
	if d.Q == nil {
		return
	}
	s := New(d)
	if !d.Config.CratesConfigured() || !s.Configured() {
		s.log().Info("crates are off: GARAGE_ADMIN_URL or GARAGE_ADMIN_TOKEN_FILE is not set")
		return
	}
	go s.Run(ctx, 10*time.Second)
}

// Run is Start's loop. retry is how long to wait between layout attempts while Garage
// is not answering.
func (s *Service) Run(ctx context.Context, retry time.Duration) {
	warned := false
	for {
		err := s.EnsureLayout(ctx)
		if err == nil {
			break
		}
		if !warned {
			// One line, no detail: the crate jobs fail with garage_unavailable meanwhile.
			s.log().Warn("garage is not ready, retrying", "code", Code(err))
			warned = true
		}
		if !sleep(ctx, retry) {
			return
		}
	}
	s.runPass("crate reconcile", s.Reconcile, ctx)
	s.runPass("crate usage", s.UsagePass, ctx)
	usage, reconcile := time.NewTicker(UsageEvery), time.NewTicker(ReconcileEvery)
	defer usage.Stop()
	defer reconcile.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-usage.C:
			s.runPass("crate usage", s.UsagePass, ctx)
		case <-reconcile.C:
			s.runPass("crate reconcile", s.Reconcile, ctx)
		}
	}
}

func (s *Service) runPass(name string, f func(context.Context) error, ctx context.Context) {
	if err := f(ctx); err != nil && ctx.Err() == nil {
		s.log().Error(name+" failed", "err", err)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
