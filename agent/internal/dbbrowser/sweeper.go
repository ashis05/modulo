package dbbrowser

import (
	"context"
	"sync"
	"time"

	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// running tracks the requests whose helper is running, so a cancel can stop one.
type running struct {
	mu sync.Mutex
	m  map[uuid.UUID]context.CancelFunc
}

var inflight = &running{m: map[uuid.UUID]context.CancelFunc{}}

func (r *running) add(id uuid.UUID, c context.CancelFunc) {
	r.mu.Lock()
	r.m[id] = c
	r.mu.Unlock()
}

func (r *running) remove(id uuid.UUID) {
	r.mu.Lock()
	delete(r.m, id)
	r.mu.Unlock()
}

func (r *running) cancel(id uuid.UUID) {
	r.mu.Lock()
	c := r.m[id]
	r.mu.Unlock()
	if c != nil {
		c()
	}
}

// StartSweeper runs until ctx ends: it listens for cancels, and at startup and
// every minute it nulls sealed inputs older than 10 minutes, deletes expired
// results and deletes request metadata older than 30 days. The same sweep covers
// the crate browser's tables (crate_requests, crate_results).
func StartSweeper(ctx context.Context, d deps.Deps) {
	if d.Pool == nil || d.Q == nil {
		return
	}
	go listenCancels(ctx, d)
	sweep := func() {
		if err := d.Q.PurgeDbBrowser(ctx); err != nil && ctx.Err() == nil {
			d.Log.Warn("database browser sweep failed")
		}
		// The crate browser's requests and results follow the same rules.
		if err := d.Q.PurgeCrateBrowser(ctx); err != nil && ctx.Err() == nil {
			d.Log.Warn("crate browser sweep failed")
		}
	}
	sweep()
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sweep()
		}
	}
}

// listenCancels turns "db_requests" notifications (the panel's cancel) into a
// stop of the running helper. The 1 s poll in run() covers a missed notification.
func listenCancels(ctx context.Context, d deps.Deps) {
	for ctx.Err() == nil {
		func() {
			conn, err := pgx.ConnectConfig(ctx, d.Pool.Config().ConnConfig)
			if err != nil {
				return
			}
			defer conn.Close(context.Background())
			if _, err := conn.Exec(ctx, "LISTEN db_requests"); err != nil {
				return
			}
			for {
				n, err := conn.WaitForNotification(ctx)
				if err != nil {
					return
				}
				id, perr := uuid.Parse(n.Payload)
				if perr != nil {
					continue
				}
				c, qerr := d.Q.GetDbRequestCancel(ctx, id)
				if qerr == nil && c.CancelRequested {
					inflight.cancel(id)
				}
			}
		}()
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	}
}
