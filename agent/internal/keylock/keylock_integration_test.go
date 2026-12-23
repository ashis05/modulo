//go:build integration

package keylock

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

func smallPool(t *testing.T, n int32) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	admin, url := testdb.New(t)
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = n
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { Close(p); p.Close() })
	return p, admin
}

// Holders of locks on different keys each need a pool connection of their
// own for the work they do under the lock. With every lock on its own pool
// connection, eight holders took all eight connections and none could work.
func TestHoldersDoNotTakePoolConnections(t *testing.T) {
	pool, _ := smallPool(t, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	held := make(chan struct{}, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lctx, unlock, err := Lock(ctx, pool, fmt.Sprintf("k:%d", i))
			if err != nil {
				errs <- err
				return
			}
			defer unlock()
			held <- struct{}{}
			<-start // every holder holds its lock before any of them works
			var n int
			if err := pool.QueryRow(lctx, "SELECT 1").Scan(&n); err != nil {
				errs <- fmt.Errorf("work under the lock: %w", err)
			}
		}(i)
	}
	for i := 0; i < 8; i++ {
		select {
		case <-held:
		case <-ctx.Done():
			t.Fatal("holders did not all get their locks")
		}
	}
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("holders starved each other of pool connections")
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// A lock lives on a database session: if it ends, the server has dropped the
// lock and the holder must be told.
func TestLostSessionCancelsHolders(t *testing.T) {
	pool, admin := smallPool(t, 4)
	ctx := context.Background()
	lctx, unlock, err := Lock(ctx, pool, "lost:1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if lctx.Err() != nil {
		t.Fatal("a fresh lock is already cancelled")
	}
	if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks WHERE locktype='advisory' AND granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lctx.Done():
		if context.Cause(lctx) != ErrLost {
			t.Fatalf("cause %v", context.Cause(lctx))
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the holder was not told that its lock was lost")
	}
	// The in-process hold stays until the holder lets go; afterwards the key is free.
	unlock()
	l2, u2, err := Lock(ctx, pool, "lost:1")
	if err != nil {
		t.Fatalf("lock after a lost session: %v", err)
	}
	if l2.Err() != nil {
		t.Fatal("the new holder is cancelled")
	}
	u2()
}

func TestCloseCancelsHoldersAndReleasesTheServerLock(t *testing.T) {
	pool, admin := smallPool(t, 4)
	ctx := context.Background()
	lctx, unlock, err := Lock(ctx, pool, "close:1")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	Close(pool)
	if lctx.Err() == nil {
		t.Fatal("shutdown did not cancel the holder")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		var n int
		if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d advisory locks left on the server after shutdown", n)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestTryLockSkipsAHeldKeyAndOtherProcesses(t *testing.T) {
	pool, admin := smallPool(t, 4)
	ctx := context.Background()
	_, unlock, err := Lock(ctx, pool, "try:1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := TryLock(ctx, pool, "try:1"); err != nil || ok {
		t.Fatalf("held in this process: ok=%v err=%v", ok, err)
	}
	unlock()
	// Held by another session (another agent): not available either.
	conn, err := admin.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock(hashtext('try:2'))"); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := TryLock(ctx, pool, "try:2"); err != nil || ok {
		t.Fatalf("held by another session: ok=%v err=%v", ok, err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock(hashtext('try:2'))"); err != nil {
		t.Fatal(err)
	}
	_, u, ok, err := TryLock(ctx, pool, "try:2")
	if err != nil || !ok {
		t.Fatalf("free key: ok=%v err=%v", ok, err)
	}
	u()
}

// One caller whose context ended must not close the shared connection and
// take every other holder's locks with it.
func TestCancelledCallerDoesNotDropOthersLocks(t *testing.T) {
	pool, admin := smallPool(t, 4)
	ctx := context.Background()
	lctx, unlock, err := Lock(ctx, pool, "p3:holder")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	dead, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, ok, err := TryLock(dead, pool, "p3:other"); ok || err == nil {
		t.Fatalf("a cancelled caller got a lock: ok=%v err=%v", ok, err)
	}
	if _, _, err := Lock(dead, pool, "p3:other2"); err == nil {
		t.Fatal("a cancelled Lock succeeded")
	}
	// A context that ends WHILE the query runs: the lock it may have taken is given back.
	for i := 0; i < 20; i++ {
		short, c2 := context.WithTimeout(ctx, time.Duration(i)*50*time.Microsecond)
		_, u, _, _ := TryLock(short, pool, "p3:race")
		if u != nil {
			u()
		}
		c2()
	}
	time.Sleep(200 * time.Millisecond)
	if lctx.Err() != nil {
		t.Fatalf("another caller's cancelled context dropped this holder's lock: %v", context.Cause(lctx))
	}
	var n int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND granted AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("%d advisory locks on the server, want exactly the holder's", n)
	}
}

// The server restarted while no lock was held; the old connection is dead
// and the first Lock after it must still work.
func TestFirstLockAfterAnIdleRestartWorks(t *testing.T) {
	pool, admin := smallPool(t, 4)
	ctx := context.Background()
	_, u, err := Lock(ctx, pool, "p4:first")
	if err != nil {
		t.Fatal(err)
	}
	u() // nobody holds anything now
	s := sessionFor(pool)
	s.mu.Lock()
	pid := s.conn.PgConn().PID()
	s.mu.Unlock()
	if _, err := admin.Exec(ctx, `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	lctx, u2, err := Lock(ctx, pool, "p4:second")
	if err != nil {
		t.Fatalf("the first lock after an idle restart failed: %v", err)
	}
	defer u2()
	if lctx.Err() != nil {
		t.Fatal("the new holder is cancelled")
	}
}
