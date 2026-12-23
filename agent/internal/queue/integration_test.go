//go:build integration

package queue_test

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func fastOpts(id string) queue.Options {
	return queue.Options{
		AgentID: id, Version: "test", MaxBuilds: 1,
		Poll: 25 * time.Millisecond, Heartbeat: 50 * time.Millisecond, Reap: time.Hour,
		StaleAfter: time.Minute, ShutdownGrace: 2 * time.Second,
		Backoff: queue.Backoff{Base: 10 * time.Millisecond, Cap: 20 * time.Millisecond},
	}
}

func start(t *testing.T, pool *pgxpool.Pool, h queue.Handlers, opt queue.Options) (stop func()) {
	t.Helper()
	w := queue.New(pool, slog.New(slog.DiscardHandler), h, opt)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

func waitFor(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestTwoWorkersClaimEachJobOnce(t *testing.T) {
	pool, _ := testdb.New(t)
	ids := make([]int64, 20)
	for i := range ids {
		ids[i] = testdb.Job(t, pool, "noop", "{}", nil, nil)
	}
	var mu sync.Mutex
	seen := map[int64]int{}
	h := queue.Handlers{"noop": func(_ context.Context, j db.Job) error {
		mu.Lock()
		seen[j.ID]++
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		return nil
	}}
	start(t, pool, h, fastOpts("w1"))
	start(t, pool, h, fastOpts("w2"))

	waitFor(t, "all jobs succeeded", 10*time.Second, func() bool {
		return testdb.Count(t, pool, `SELECT 1 FROM jobs WHERE status = 'succeeded'`) == 20
	})
	mu.Lock()
	defer mu.Unlock()
	for _, id := range ids {
		if seen[id] != 1 {
			t.Errorf("job %d handled %d times", id, seen[id])
		}
		if r := testdb.GetJob(t, pool, id); r.Attempts != 1 {
			t.Errorf("job %d attempts = %d", id, r.Attempts)
		}
	}
}

func TestFutureRunAfterIsNotClaimed(t *testing.T) {
	pool, _ := testdb.New(t)
	id := testdb.Job(t, pool, "noop", "{}", nil, nil)
	_, err := pool.Exec(context.Background(), `UPDATE jobs SET run_after = now() + interval '1 hour' WHERE id = $1`, id)
	if err != nil {
		t.Fatal(err)
	}
	called := make(chan struct{}, 1)
	start(t, pool, queue.Handlers{"noop": func(context.Context, db.Job) error { called <- struct{}{}; return nil }}, fastOpts("w"))
	select {
	case <-called:
		t.Fatal("job with a future run_after was claimed")
	case <-time.After(400 * time.Millisecond):
	}
	if r := testdb.GetJob(t, pool, id); r.Status != "queued" {
		t.Fatalf("status = %s", r.Status)
	}
}

func TestNotifyWakesSleepingWorker(t *testing.T) {
	pool, _ := testdb.New(t)
	opt := fastOpts("w")
	opt.Poll = time.Hour // only NOTIFY can wake it
	got := make(chan struct{}, 1)
	start(t, pool, queue.Handlers{"noop": func(context.Context, db.Job) error { got <- struct{}{}; return nil }}, opt)
	time.Sleep(300 * time.Millisecond) // let LISTEN settle
	testdb.Job(t, pool, "noop", "{}", nil, nil)
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("NOTIFY did not wake the worker")
	}
}

func TestPanicIsRetriedThenFailsAndLoopSurvives(t *testing.T) {
	pool, _ := testdb.New(t)
	bad := testdb.Job(t, pool, "boom", "{}", nil, nil)
	good := testdb.Job(t, pool, "noop", "{}", nil, nil)
	h := queue.Handlers{
		"boom": func(context.Context, db.Job) error { panic("kaboom") },
		"noop": func(context.Context, db.Job) error { return nil },
	}
	start(t, pool, h, fastOpts("w"))
	waitFor(t, "panicking job failed", 10*time.Second, func() bool {
		return testdb.GetJob(t, pool, bad).Status == "failed"
	})
	if r := testdb.GetJob(t, pool, bad); r.Attempts != 3 {
		t.Fatalf("attempts = %d, want 3 (max_attempts)", r.Attempts)
	}
	waitFor(t, "good job succeeded", 5*time.Second, func() bool {
		return testdb.GetJob(t, pool, good).Status == "succeeded"
	})
	// The loop keeps going after panics.
	later := testdb.Job(t, pool, "noop", "{}", nil, nil)
	waitFor(t, "later job succeeded", 5*time.Second, func() bool {
		return testdb.GetJob(t, pool, later).Status == "succeeded"
	})
}

func TestPermanentErrorDoesNotRetry(t *testing.T) {
	pool, _ := testdb.New(t)
	id := testdb.Job(t, pool, "noop", "{}", nil, nil)
	start(t, pool, queue.Handlers{"noop": func(context.Context, db.Job) error {
		return queue.Permanent(fmt.Errorf("nope"))
	}}, fastOpts("w"))
	waitFor(t, "failed", 5*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == "failed" })
	if r := testdb.GetJob(t, pool, id); r.Attempts != 1 || r.Error != "nope" {
		t.Fatalf("got %+v", r)
	}
}

func TestReaperRequeuesThenFails(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	q := db.New(pool)
	proj := testdb.Project(t, pool, "p1")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	app := testdb.App(t, pool, proj, "site", 10, "main")
	build := testdb.Build(t, pool, app)
	payload := fmt.Sprintf(`{"build_id":"%s"}`, build)
	id := testdb.Job(t, pool, "build", payload, &proj, nil)

	// A dead agent claims the build job and the build starts.
	if _, err := q.ClaimJob(ctx, db.ClaimJobParams{AgentID: pgtype.Text{String: "dead", Valid: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE builds SET status = 'running', started_at = now() WHERE id = $1`, build); err != nil {
		t.Fatal(err)
	}
	if err := q.InsertBuildLogLine(ctx, db.InsertBuildLogLineParams{BuildID: build, Line: "hello"}); err != nil {
		t.Fatal(err)
	}
	// Fresh heartbeat: nothing to reap.
	opt := fastOpts("w")
	opt.StaleAfter = 2 * time.Second
	w := queue.New(pool, slog.New(slog.DiscardHandler), queue.Handlers{}, opt)
	w.ReapOnce(ctx)
	if r := testdb.GetJob(t, pool, id); r.Status != "running" {
		t.Fatalf("fresh job reaped: %+v", r)
	}

	time.Sleep(2200 * time.Millisecond)
	w.ReapOnce(ctx)
	if r := testdb.GetJob(t, pool, id); r.Status != "queued" || r.Error != "heartbeat lost" || r.LockedBy != "" {
		t.Fatalf("after reap: %+v", r)
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM builds WHERE id = $1`, build).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("build status = %q (%v), want queued", status, err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM build_log_lines WHERE build_id = $1`, build); n != 0 {
		t.Fatalf("log lines not cleared: %d", n)
	}

	// Out of attempts: fails, and the build is marked failed.
	if _, err := pool.Exec(ctx, `UPDATE jobs SET attempts = max_attempts, status = 'running', locked_by = 'dead', heartbeat_at = now() - interval '1 minute' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE builds SET status = 'running' WHERE id = $1`, build); err != nil {
		t.Fatal(err)
	}
	w.ReapOnce(ctx)
	if r := testdb.GetJob(t, pool, id); r.Status != "failed" {
		t.Fatalf("after final reap: %+v", r)
	}
	if err := pool.QueryRow(ctx, `SELECT status FROM builds WHERE id = $1`, build).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("build status = %q (%v), want failed", status, err)
	}
}

func TestBuildSlotsHoldBuildsBack(t *testing.T) {
	pool, _ := testdb.New(t)
	b1 := testdb.Job(t, pool, "build", "{}", nil, nil)
	b2 := testdb.Job(t, pool, "build", "{}", nil, nil)
	n := testdb.Job(t, pool, "noop", "{}", nil, nil)
	release := make(chan struct{})
	var mu sync.Mutex
	active, peak := 0, 0
	h := queue.Handlers{
		"build": func(context.Context, db.Job) error {
			mu.Lock()
			active++
			peak = max(peak, active)
			mu.Unlock()
			<-release
			mu.Lock()
			active--
			mu.Unlock()
			return nil
		},
		"noop": func(context.Context, db.Job) error { return nil },
	}
	start(t, pool, h, fastOpts("w")) // MaxBuilds = 1
	waitFor(t, "noop ran while a build holds the slot", 5*time.Second, func() bool {
		return testdb.GetJob(t, pool, n).Status == "succeeded"
	})
	// The second build stays queued in the database while the first runs.
	time.Sleep(200 * time.Millisecond)
	running := testdb.Count(t, pool, `SELECT 1 FROM jobs WHERE type = 'build' AND status = 'running'`)
	queued := testdb.Count(t, pool, `SELECT 1 FROM jobs WHERE type = 'build' AND status = 'queued'`)
	if running != 1 || queued != 1 {
		t.Fatalf("running=%d queued=%d, want 1 and 1", running, queued)
	}
	close(release)
	waitFor(t, "both builds done", 5*time.Second, func() bool {
		return testdb.GetJob(t, pool, b1).Status == "succeeded" && testdb.GetJob(t, pool, b2).Status == "succeeded"
	})
	if peak != 1 {
		t.Fatalf("peak concurrent builds = %d", peak)
	}
}

func TestShutdownRequeuesRunningBuildWithoutCountingAttempt(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	app := testdb.App(t, pool, proj, "site", 10, "main")
	build := testdb.Build(t, pool, app)
	id := testdb.Job(t, pool, "build", fmt.Sprintf(`{"build_id":"%s"}`, build), &proj, nil)
	started := make(chan struct{})
	stop := start(t, pool, queue.Handlers{"build": func(ctx context.Context, _ db.Job) error {
		close(started)
		<-ctx.Done()
		return ctx.Err()
	}}, fastOpts("w"))
	<-started
	stop()
	r := testdb.GetJob(t, pool, id)
	if r.Status != "queued" || r.Attempts != 0 {
		t.Fatalf("after shutdown: %+v", r)
	}
}

// A prune someone asked for runs only for a platform admin who still passes the
// sign-in gate. A project role, even owner, is not enough. The agent's own
// scheduled prune (no requester) and other job types are unchanged, an unknown
// type with a requester is still refused, and a refused prune is failed once
// (no requeue).
func TestPlatformAdminJobRecheck(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	admin := testdb.User(t, pool, true)
	owner := testdb.User(t, pool, false)
	demoted := testdb.User(t, pool, false) // was an admin, now a plain user
	blockedAdmin := testdb.User(t, pool, true)
	testdb.Member(t, pool, proj, owner, "owner")
	testdb.Block(t, pool, blockedAdmin)

	type c struct {
		name string
		typ  string
		user *uuid.UUID
		ok   bool
	}
	cases := []c{
		{"admin prune runs", "prune_build_cache", &admin, true},
		{"project owner prune refused", "prune_build_cache", &owner, false},
		{"demoted admin prune refused", "prune_build_cache", &demoted, false},
		{"blocked admin prune refused", "prune_build_cache", &blockedAdmin, false},
		{"scheduled prune runs", "prune_build_cache", nil, true},
		{"other type unchanged", "noop", &owner, true},
		{"unknown type with a requester refused", "mystery", &admin, false},
	}
	ids := map[string]int64{}
	for _, tc := range cases {
		var p *uuid.UUID // a project-less job; noop needs the owner's project
		if tc.typ == "noop" {
			p = &proj
		}
		ids[tc.name] = testdb.Job(t, pool, tc.typ, `{}`, p, tc.user)
	}
	var mu sync.Mutex
	ran := map[int64]bool{}
	h := func(_ context.Context, j db.Job) error {
		mu.Lock()
		ran[j.ID] = true
		mu.Unlock()
		return nil
	}
	start(t, pool, queue.Handlers{"prune_build_cache": h, "noop": h, "mystery": h}, fastOpts("w"))

	for _, tc := range cases {
		id := ids[tc.name]
		want := "succeeded"
		if !tc.ok {
			want = "failed"
		}
		waitFor(t, tc.name, 10*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == want })
		mu.Lock()
		if ran[id] != tc.ok {
			t.Errorf("%s: handler ran = %v", tc.name, ran[id])
		}
		mu.Unlock()
		if r := testdb.GetJob(t, pool, id); !tc.ok && (r.Error != "forbidden" || r.Attempts != 1) {
			t.Errorf("%s: %+v", tc.name, r)
		}
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM audit_log WHERE action = 'job.refused'`); n != 4 {
		t.Errorf("job.refused audit rows = %d, want 4", n)
	}
}

func TestRoleRecheck(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	dev := testdb.User(t, pool, false)
	viewer := testdb.User(t, pool, false)
	gone := testdb.User(t, pool, false) // had a role once, now none
	admin := testdb.User(t, pool, true) // platform admin, no membership
	blocked := testdb.User(t, pool, false)
	noRule := testdb.User(t, pool, false)
	blockedAdmin := testdb.User(t, pool, true)
	noRuleAdmin := testdb.User(t, pool, true)
	projAdmin := testdb.User(t, pool, false)
	testdb.Member(t, pool, proj, dev, "developer")
	testdb.Member(t, pool, proj, projAdmin, "admin")
	testdb.Member(t, pool, proj, viewer, "viewer")
	testdb.Member(t, pool, proj, blocked, "owner")
	testdb.Member(t, pool, proj, noRule, "owner")
	testdb.Block(t, pool, blocked)
	testdb.DropAllow(t, pool, noRule)
	testdb.Block(t, pool, blockedAdmin)
	testdb.DropAllow(t, pool, noRuleAdmin)
	testdb.Installation(t, pool, 1, 10, "acme/site")
	app := testdb.App(t, pool, proj, "site", 10, "main")

	type c struct {
		name string
		user *uuid.UUID
		ok   bool
	}
	cases := []c{
		{"developer refused (deploy.approve needed)", &dev, false},
		{"project admin allowed", &projAdmin, true},
		{"viewer refused", &viewer, false},
		{"user who lost the role refused", &gone, false},
		{"platform admin allowed", &admin, true},
		{"blocked owner refused", &blocked, false},
		{"owner whose allow rule was removed refused", &noRule, false},
		{"blocked platform admin refused", &blockedAdmin, false},
		{"platform admin without an allow rule refused", &noRuleAdmin, false},
		{"null requested_by skips the check", nil, true},
	}
	jobs := map[string]int64{}
	builds := map[string]uuid.UUID{}
	for _, tc := range cases {
		b := testdb.Build(t, pool, app)
		builds[tc.name] = b
		jobs[tc.name] = testdb.Job(t, pool, "build", fmt.Sprintf(`{"build_id":"%s"}`, b), &proj, tc.user)
	}
	var mu sync.Mutex
	ran := map[int64]bool{}
	start(t, pool, queue.Handlers{"build": func(_ context.Context, j db.Job) error {
		mu.Lock()
		ran[j.ID] = true
		mu.Unlock()
		return nil
	}}, fastOpts("w"))

	for _, tc := range cases {
		id := jobs[tc.name]
		want := "succeeded"
		if !tc.ok {
			want = "failed"
		}
		waitFor(t, tc.name, 10*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == want })
		mu.Lock()
		if ran[id] != tc.ok {
			t.Errorf("%s: handler ran = %v", tc.name, ran[id])
		}
		mu.Unlock()
		r := testdb.GetJob(t, pool, id)
		if !tc.ok {
			if r.Error != "forbidden" || r.Attempts != 1 {
				t.Errorf("%s: %+v", tc.name, r)
			}
			var st string
			if err := pool.QueryRow(context.Background(), `SELECT status FROM builds WHERE id = $1`, builds[tc.name]).Scan(&st); err != nil || st != "cancelled" {
				t.Errorf("%s: build status %q (%v)", tc.name, st, err)
			}
		}
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM audit_log WHERE action = 'job.refused'`); n != 7 {
		t.Errorf("job.refused audit rows = %d, want 7", n)
	}
}

// Ending access only takes it away, so a requester who was blocked since still
// gets a close or remove done. Starting access (login, open) is refused.
func TestBlockedRequesterMayStillEndAccess(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	u := testdb.User(t, pool, false)
	testdb.Member(t, pool, proj, u, "owner")
	testdb.Block(t, pool, u)
	closeID := testdb.Job(t, pool, "db_access_close", `{}`, &proj, &u)
	removeID := testdb.Job(t, pool, "db_access_remove", `{}`, &proj, &u)
	openID := testdb.Job(t, pool, "db_access_open", `{}`, &proj, &u)
	var mu sync.Mutex
	ran := map[string]bool{}
	h := func(typ string) queue.Handler {
		return func(context.Context, db.Job) error {
			mu.Lock()
			ran[typ] = true
			mu.Unlock()
			return nil
		}
	}
	start(t, pool, queue.Handlers{"db_access_close": h("close"), "db_access_remove": h("remove"), "db_access_open": h("open")}, fastOpts("w"))
	waitFor(t, "close", 10*time.Second, func() bool { return testdb.GetJob(t, pool, closeID).Status == "succeeded" })
	waitFor(t, "remove", 10*time.Second, func() bool { return testdb.GetJob(t, pool, removeID).Status == "succeeded" })
	waitFor(t, "open", 10*time.Second, func() bool { return testdb.GetJob(t, pool, openID).Status == "failed" })
	mu.Lock()
	defer mu.Unlock()
	if !ran["close"] || !ran["remove"] || ran["open"] {
		t.Fatalf("ran: %v", ran)
	}
}

// A change_apply job the queue refuses must not leave its request applying.
func TestRefusedChangeApplyFailsItsRequest(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	admin := testdb.User(t, pool, false)
	testdb.Member(t, pool, proj, admin, "admin")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	app := testdb.App(t, pool, proj, "site", 10, "main")
	var req uuid.UUID
	if err := pool.QueryRow(context.Background(), `
INSERT INTO change_requests (project_id, kind, status, app_id, plan_hash, decided_by, decided_at)
VALUES ($1, 'build', 'applying', $2, repeat('a', 64), $3, now()) RETURNING id`, proj, app, admin).Scan(&req); err != nil {
		t.Fatal(err)
	}
	// The approver lost the role before the job ran.
	if _, err := pool.Exec(context.Background(), `DELETE FROM memberships WHERE user_id = $1`, admin); err != nil {
		t.Fatal(err)
	}
	id := testdb.Job(t, pool, "change_apply", fmt.Sprintf(`{"request_id":"%s","plan_hash":"x"}`, req), &proj, &admin)
	start(t, pool, queue.Handlers{"change_apply": func(context.Context, db.Job) error { t.Error("handler ran"); return nil }}, fastOpts("w"))
	waitFor(t, "job failed", 10*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == "failed" })
	waitFor(t, "request failed", 10*time.Second, func() bool {
		return testdb.Count(t, pool, `SELECT 1 FROM change_requests WHERE id = $1 AND status = 'failed'`, req) == 1
	})
}
