// Package keylock is the per-key lock the database, deploy and delete jobs
// share. It is a Postgres advisory lock (so a second agent process, as during
// a rolling restart, still excludes the first) behind an in-process queue.
//
// Two properties matter:
//
//   - A job that waits holds no pool connection while it waits.
//   - A job that HOLDS the lock holds no pool connection either. Every lock of
//     the process lives on ONE dedicated connection per pool (outside the pool,
//     one more connection on the Postgres server, whatever the number of
//     holders), so eight holders on eight different databases cannot take all
//     eight pool connections and starve each other of the second connection
//     each needs to do its work.
//
// Advisory locks belong to a database session. If that session ends (a
// restart of Postgres, a network cut), the server drops every lock with it.
// Lock therefore returns a context that is cancelled the moment the session is
// lost, and a holder must do its work under that context: it must not go on
// believing it holds a lock the server has already given away. The
// in-process hold is kept until the holder releases, so a new waiter in this
// process cannot start meanwhile either.
package keylock

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pollEvery is how often a waiter retries an advisory lock held by another
// process. A waiter holds no connection between tries.
const pollEvery = 250 * time.Millisecond

// watchEvery is how often an idle lock session is checked, so a dropped one is
// noticed while holders are busy elsewhere (in docker, not in Postgres).
const watchEvery = 5 * time.Second

// opTimeout bounds one lock, unlock or ping on the lock session.
const opTimeout = 10 * time.Second

// ErrLost is the cause of the context of a holder whose lock session ended.
var ErrLost = errors.New("the database lock was lost with its connection")

// gate is an in-process mutex per key that a waiter can leave when its context
// ends.
type gate struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

var process = &gate{locks: map[string]chan struct{}{}}

func (g *gate) lock(ctx context.Context, key string) (func(), error) {
	for {
		g.mu.Lock()
		ch, held := g.locks[key]
		if !held {
			ch = make(chan struct{})
			g.locks[key] = ch
			g.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					g.mu.Lock()
					delete(g.locks, key)
					g.mu.Unlock()
					close(ch)
				})
			}, nil
		}
		g.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// session is the one dedicated connection of a pool, and the holders on it.
type session struct {
	pool *pgxpool.Pool

	mu      sync.Mutex // serialises use of conn, and guards the fields below
	conn    *pgx.Conn
	holders map[*holder]struct{}
	closed  bool
	stop    chan struct{}
}

type holder struct {
	key    string
	cancel context.CancelCauseFunc
}

var (
	sessionsMu sync.Mutex
	sessions   = map[*pgxpool.Pool]*session{}
)

func sessionFor(pool *pgxpool.Pool) *session {
	sessionsMu.Lock()
	defer sessionsMu.Unlock()
	s := sessions[pool]
	if s == nil {
		s = &session{pool: pool, holders: map[*holder]struct{}{}}
		sessions[pool] = s
	}
	return s
}

// Close ends the lock session of a pool (at shutdown): the server releases its
// locks and every holder's context is cancelled.
func Close(pool *pgxpool.Pool) {
	sessionsMu.Lock()
	s := sessions[pool]
	delete(sessions, pool)
	sessionsMu.Unlock()
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	s.dropLocked()
	s.mu.Unlock()
}

// dropLocked ends the connection and tells every holder. s.mu must be held.
func (s *session) dropLocked() {
	if s.conn != nil {
		bg, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.conn.Close(bg)
		cancel()
		s.conn = nil
	}
	for h := range s.holders {
		h.cancel(ErrLost)
	}
	s.holders = map[*holder]struct{}{}
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
}

// connLocked returns the live connection, opening it if need be. s.mu held.
func (s *session) connLocked(ctx context.Context) (*pgx.Conn, error) {
	if s.closed {
		return nil, errors.New("keylock: closed")
	}
	if s.conn != nil && !s.conn.IsClosed() {
		return s.conn, nil
	}
	if s.conn != nil { // it died: whoever held a lock on it has lost it
		s.dropLocked()
	}
	cctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	c, err := pgx.ConnectConfig(cctx, s.pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, fmt.Errorf("open lock connection: %w", err)
	}
	s.conn = c
	s.stop = make(chan struct{})
	go s.watch(c, s.stop)
	return c, nil
}

// watch notices a dropped lock session while its holders are idle.
func (s *session) watch(c *pgx.Conn, stop chan struct{}) {
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		s.mu.Lock()
		if s.conn != c {
			s.mu.Unlock()
			return
		}
		if len(s.holders) > 0 {
			ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
			_, err := c.Exec(ctx, "SELECT 1")
			cancel()
			if err != nil {
				s.dropLocked()
				s.mu.Unlock()
				return
			}
		}
		s.mu.Unlock()
	}
}

// tryLock takes the advisory lock on the shared connection. The query runs
// under its own timeout, NOT under the caller's context: pgx closes a connection
// whose query is cancelled midway, and this connection carries every other
// holder's locks. If the caller's context has ended by the time the query is
// done, a lock that was taken is given back at once.
//
// A first failure with no holder on the connection (the server restarted while
// everything was idle, so the old connection is dead without anyone knowing) is
// not an error: the connection is replaced and the lock tried once more.
func (s *session) tryLock(ctx context.Context, key string) (*holder, context.Context, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, false, err
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		c, err := s.connLocked(ctx)
		if err != nil {
			return nil, nil, false, err
		}
		octx, cancel := context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
		var got bool
		err = c.QueryRow(octx, "SELECT pg_try_advisory_lock(hashtext($1))", key).Scan(&got)
		cancel()
		if err != nil {
			lastErr = fmt.Errorf("lock: %w", err)
			idle := len(s.holders) == 0
			s.dropLocked() // an unknown state of the session: start over
			if idle {
				continue // nobody lost anything: reconnect and try again
			}
			return nil, nil, false, lastErr
		}
		if !got {
			return nil, nil, false, nil
		}
		if err := ctx.Err(); err != nil { // the caller left while the query ran
			uctx, ucancel := context.WithTimeout(context.WithoutCancel(ctx), opTimeout)
			if _, uerr := c.Exec(uctx, "SELECT pg_advisory_unlock(hashtext($1))", key); uerr != nil {
				s.dropLocked()
			}
			ucancel()
			return nil, nil, false, err
		}
		hctx, hcancel := context.WithCancelCause(ctx)
		h := &holder{key: key, cancel: hcancel}
		s.holders[h] = struct{}{}
		return h, hctx, true, nil
	}
	return nil, nil, false, lastErr
}

func (s *session) unlock(h *holder) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.holders[h]; !ok {
		return // lost already: the server released it with the session
	}
	delete(s.holders, h)
	h.cancel(context.Canceled)
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if s.conn == nil {
		return
	}
	if _, err := s.conn.Exec(ctx, "SELECT pg_advisory_unlock(hashtext($1))", h.key); err != nil {
		s.dropLocked() // dropping the session releases every lock it holds
	}
}

// Lock takes the lock named key: first in this process, then as an advisory
// lock on the pool's dedicated lock connection. It returns a context that is
// cancelled if the lock is lost, and the function that releases the lock. While
// it waits, a call holds no pool connection.
func Lock(ctx context.Context, pool *pgxpool.Pool, key string) (context.Context, func(), error) {
	release, err := process.lock(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	s := sessionFor(pool)
	for {
		h, hctx, got, err := s.tryLock(ctx, key)
		if err != nil {
			release()
			return nil, nil, err
		}
		if got {
			var once sync.Once
			return hctx, func() {
				once.Do(func() {
					s.unlock(h)
					release()
				})
			}, nil
		}
		select {
		case <-time.After(pollEvery):
		case <-ctx.Done():
			release()
			return nil, nil, ctx.Err()
		}
	}
}

// TryLock is Lock without the waiting: it returns ok=false at once if the key is
// held, in this process or by another one.
func TryLock(ctx context.Context, pool *pgxpool.Pool, key string) (context.Context, func(), bool, error) {
	rel, ok := process.try(key)
	if !ok {
		return nil, nil, false, nil
	}
	s := sessionFor(pool)
	h, hctx, got, err := s.tryLock(ctx, key)
	if err != nil || !got {
		rel()
		return nil, nil, false, err
	}
	var once sync.Once
	return hctx, func() {
		once.Do(func() {
			s.unlock(h)
			rel()
		})
	}, true, nil
}

func (g *gate) try(key string) (func(), bool) {
	g.mu.Lock()
	if _, held := g.locks[key]; held {
		g.mu.Unlock()
		return nil, false
	}
	ch := make(chan struct{})
	g.locks[key] = ch
	g.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.locks, key)
			g.mu.Unlock()
			close(ch)
		})
	}, true
}

// CtxLocker is a locker that also reports a lost lock through the context.
type CtxLocker interface {
	LockCtx(ctx context.Context, key string) (context.Context, func(), error)
	TryLockCtx(ctx context.Context, key string) (context.Context, func(), bool, error)
}

// Plain is the locker the services already had.
type Plain interface {
	Lock(ctx context.Context, key string) (func(), error)
}

// Via takes key on any locker: a CtxLocker gives its lost-lock context, a plain
// one (tests) leaves ctx as it was.
func Via(ctx context.Context, l Plain, key string) (context.Context, func(), error) {
	if c, ok := l.(CtxLocker); ok {
		return c.LockCtx(ctx, key)
	}
	u, err := l.Lock(ctx, key)
	return ctx, u, err
}

// TryVia is Via without the waiting. A locker that cannot try just waits.
func TryVia(ctx context.Context, l Plain, key string) (context.Context, func(), bool, error) {
	if c, ok := l.(CtxLocker); ok {
		return c.TryLockCtx(ctx, key)
	}
	u, err := l.Lock(ctx, key)
	return ctx, u, err == nil, err
}
