//go:build integration

package prune_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/prune"
	"github.com/ashis05/modulo/agent/internal/testdb"
)

type fakePruner struct{ keep int64 }

func (f *fakePruner) Prune(_ context.Context, keep int64) (int64, error) {
	f.keep = keep
	return 123 << 20, nil
}

func TestCleanupDeletesOldLinesAndDeliveriesInBatches(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	proj := testdb.Project(t, pool, "p")
	testdb.Installation(t, pool, 1, 10, "a/b")
	app := testdb.App(t, pool, proj, "site", 10, "main")
	build := testdb.Build(t, pool, app)
	// 12,000 old lines (more than two batches of 5,000) and 3 recent ones.
	if _, err := pool.Exec(ctx, `INSERT INTO build_log_lines (build_id, seq, ts, line)
		SELECT $1, g, now() - interval '31 days', 'old' FROM generate_series(0, 11999) g`, build); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO build_log_lines (build_id, seq, ts, line)
		SELECT $1, g, now() - interval '1 day', 'new' FROM generate_series(12000, 12002) g`, build); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO github_deliveries (delivery_id, event, received_at, payload) VALUES
		(gen_random_uuid(), 'push', now() - interval '40 days', '{}'),
		(gen_random_uuid(), 'push', now() - interval '1 day', '{}')`); err != nil {
		t.Fatal(err)
	}

	if err := prune.Cleanup(ctx, db.New(pool), slog.New(slog.DiscardHandler), time.Now().Add(-prune.Retention)); err != nil {
		t.Fatal(err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM build_log_lines`); n != 3 {
		t.Fatalf("log lines left = %d, want 3", n)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM github_deliveries`); n != 1 {
		t.Fatalf("deliveries left = %d, want 1", n)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM builds`); n != 1 {
		t.Fatal("builds rows must stay")
	}
}

func TestScheduleOnce(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	q := db.New(pool)

	ok, err := prune.ScheduleOnce(ctx, q)
	if err != nil || !ok {
		t.Fatalf("first call: %v %v", ok, err)
	}
	if ok, _ := prune.ScheduleOnce(ctx, q); ok {
		t.Fatal("queued twice")
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'running'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := prune.ScheduleOnce(ctx, q); ok {
		t.Fatal("queued while one is running")
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'succeeded', finished_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := prune.ScheduleOnce(ctx, q); ok {
		t.Fatal("queued within 24 h of the last run")
	}
	if _, err := pool.Exec(ctx, `UPDATE jobs SET finished_at = now() - interval '25 hours'`); err != nil {
		t.Fatal(err)
	}
	if ok, _ := prune.ScheduleOnce(ctx, q); !ok {
		t.Fatal("not queued although the last run was 25 h ago")
	}
}

// A manual prune the agent refused ends as failed, and a failed one never
// blocks the schedule.
func TestScheduleOnceIgnoresRefusedManualPrune(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	user := testdb.User(t, pool, false)
	testdb.Job(t, pool, "prune_build_cache", `{}`, nil, &user)
	if _, err := pool.Exec(ctx, `UPDATE jobs SET status = 'failed', error = 'forbidden', finished_at = now()`); err != nil {
		t.Fatal(err)
	}
	if ok, err := prune.ScheduleOnce(ctx, db.New(pool)); err != nil || !ok {
		t.Fatalf("schedule after a refused manual prune: %v %v", ok, err)
	}
}

func TestHandlerPrunesWithConfiguredBudget(t *testing.T) {
	pool, _ := testdb.New(t)
	d := deps.Deps{Pool: pool, Q: db.New(pool), Log: slog.New(slog.DiscardHandler), Config: config.Config{BuildCacheKeepGB: 12}}
	f := &fakePruner{}
	prune.TmpRoot = t.TempDir() // never prune the real /tmp from a test
	if err := prune.Handler(d, f)(context.Background(), db.Job{}); err != nil {
		t.Fatal(err)
	}
	if f.keep != 12<<30 {
		t.Fatalf("keep = %d, want 12 GiB", f.keep)
	}
}

// Old finished release runs go, the newest 50 of an app stay,
// and a run that is not finished is never deleted.
func TestCleanupDeletesOldReleaseRunsButKeepsTheNewest50(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	proj := testdb.Project(t, pool, "p")
	testdb.Installation(t, pool, 1, 10, "a/b")
	app := testdb.App(t, pool, proj, "site", 10, "main")
	ins := func(n int, age, status string) {
		fin := "now()"
		if status == "running" {
			fin = "NULL"
		}
		if _, err := pool.Exec(ctx, `INSERT INTO release_runs (app_id, project_id, kind, status, command, created_at, finished_at)
			SELECT $1, $2, 'rollback_command', $4, 'down', now() - ($3::text)::interval - g * interval '1 minute', `+fin+`
			FROM generate_series(1, $5::int) g`, app, proj, age, status, n); err != nil {
			t.Fatal(err)
		}
	}
	ins(60, "40 days", "succeeded") // 60 old finished runs
	if _, err := pool.Exec(ctx, `INSERT INTO release_log_lines (run_id, seq, ts, line)
		SELECT id, 0, now() - interval '40 days', 'old' FROM release_runs LIMIT 3`); err != nil {
		t.Fatal(err)
	}
	if err := prune.Cleanup(ctx, db.New(pool), slog.New(slog.DiscardHandler), time.Now().Add(-prune.Retention)); err != nil {
		t.Fatal(err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM release_runs`); n != 50 {
		t.Fatalf("runs left = %d, want the newest 50", n)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM release_log_lines`); n != 0 {
		t.Fatalf("old release log lines left = %d", n)
	}
	// Recent and unfinished runs are never deleted; the old finished ones above
	// the newest 50 of the app go.
	ins(10, "1 day", "succeeded")
	ins(1, "40 days", "running")
	if err := prune.Cleanup(ctx, db.New(pool), slog.New(slog.DiscardHandler), time.Now().Add(-prune.Retention)); err != nil {
		t.Fatal(err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM release_runs`); n != 50 {
		t.Fatalf("runs left = %d, want 50", n)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM release_runs WHERE created_at > now() - interval '2 days'`); n != 10 {
		t.Fatalf("recent runs left = %d, want 10", n)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM release_runs WHERE status = 'running'`); n != 1 {
		t.Fatalf("running runs left = %d, want 1", n)
	}
}
