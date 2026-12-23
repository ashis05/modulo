//go:build integration

package retention_test

import (
	"context"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/retention"
	"github.com/ashis05/modulo/agent/internal/testdb"
)

func TestScheduleOnceIsWeeklyAndIdempotent(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	q := db.New(pool)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC) // Monday after the slot

	if ok, err := retention.ScheduleOnce(ctx, q, now); err != nil || !ok {
		t.Fatalf("first call: ok=%v err=%v", ok, err)
	}
	if ok, _ := retention.ScheduleOnce(ctx, q, now); ok {
		t.Fatal("a queued job must block a second one")
	}
	// It runs and succeeds after the slot: nothing more until the next slot.
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status='succeeded', finished_at=$1 WHERE type='prune_registry'`, now); err != nil {
		t.Fatal(err)
	}
	if ok, _ := retention.ScheduleOnce(ctx, q, now.Add(24*time.Hour)); ok {
		t.Fatal("already ran since the slot")
	}
	if ok, err := retention.ScheduleOnce(ctx, q, now.Add(6*24*time.Hour+12*time.Hour)); err != nil || !ok {
		t.Fatalf("next Sunday night slot should queue: ok=%v err=%v", ok, err)
	}
}

func TestFailedRunBlocksUntilNextSlot(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	q := db.New(pool)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	if _, err := pool.Exec(ctx, `INSERT INTO jobs (type, status, finished_at) VALUES ('prune_registry', 'failed', $1)`, now); err != nil {
		t.Fatal(err)
	}
	if ok, _ := retention.ScheduleOnce(ctx, q, now.Add(time.Hour)); ok {
		t.Fatal("a failed run must not be re-queued hourly")
	}
}

func TestDelayedJobAndGCBookkeeping(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	q := db.New(pool)

	delayed := db.InsertDelayedJobIfNoneQueuedParams{Type: "prune_registry", Payload: []byte(`{}`), DelaySecs: 300}
	if _, err := q.InsertDelayedJobIfNoneQueued(ctx, delayed); err != nil {
		t.Fatal(err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM jobs WHERE type='prune_registry' AND run_after > now() + interval '4 minutes'`); n != 1 {
		t.Fatalf("delayed job not scheduled about 5 minutes out (%d)", n)
	}
	if _, err := q.InsertDelayedJobIfNoneQueued(ctx, delayed); err == nil {
		t.Fatal("a second queued job must not be inserted")
	}

	proj := testdb.Project(t, pool, "p")
	testdb.Installation(t, pool, 1, 10, "a/b")
	app := testdb.App(t, pool, proj, "site", 10, "main")
	b := testdb.Build(t, pool, app)
	if n, _ := q.CountImagesPrunedAfterLastGC(ctx); n != 0 {
		t.Fatalf("pending = %d", n)
	}
	if err := q.MarkBuildImagePruned(ctx, b); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.CountImagesPrunedAfterLastGC(ctx); n != 1 {
		t.Fatalf("pending = %d, want 1", n)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO jobs (type, status, finished_at) VALUES ('prune_registry', 'succeeded', now() + interval '1 second')`); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.CountImagesPrunedAfterLastGC(ctx); n != 0 {
		t.Fatalf("pending after a successful GC = %d, want 0", n)
	}
}
