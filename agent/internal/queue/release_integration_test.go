//go:build integration

package queue_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

// release_rollback and release_restore need deploy.approve. A developer's
// job, a viewer's and a blocked admin's are refused without the handler running,
// and the queued run that holds the app's one-action slot is failed (not_allowed),
// so the slot is free again. A project admin's and a platform admin's pass.
func TestReleaseActionRoleRecheck(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	dev := testdb.User(t, pool, false)
	viewer := testdb.User(t, pool, false)
	projAdmin := testdb.User(t, pool, false)
	platform := testdb.User(t, pool, true)
	blockedAdmin := testdb.User(t, pool, false)
	testdb.Member(t, pool, proj, dev, "developer")
	testdb.Member(t, pool, proj, viewer, "viewer")
	testdb.Member(t, pool, proj, projAdmin, "admin")
	testdb.Member(t, pool, proj, blockedAdmin, "admin")
	testdb.Block(t, pool, blockedAdmin)
	testdb.Installation(t, pool, 1, 10, "acme/site")

	type c struct {
		name string
		typ  string
		user uuid.UUID
		ok   bool
	}
	cases := []c{
		{"developer rollback", "release_rollback", dev, false},
		{"developer restore", "release_restore", dev, false},
		{"viewer rollback", "release_rollback", viewer, false},
		{"blocked admin restore", "release_restore", blockedAdmin, false},
		{"project admin rollback", "release_rollback", projAdmin, true},
		{"platform admin restore", "release_restore", platform, true},
	}
	jobs := map[string]int64{}
	runs := map[string]uuid.UUID{}
	for i, tc := range cases {
		app := testdb.App(t, pool, proj, fmt.Sprintf("site%d", i), 10, "main")
		kind, cmd := "rollback_command", "'down'"
		if tc.typ == "release_restore" {
			kind, cmd = "restore", "NULL"
		}
		var run uuid.UUID
		if err := pool.QueryRow(context.Background(), fmt.Sprintf(
			`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by) VALUES ($1, $2, '%s', 'queued', %s, $3) RETURNING id`, kind, cmd),
			app, proj, tc.user).Scan(&run); err != nil {
			t.Fatal(err)
		}
		runs[tc.name] = run
		jobs[tc.name] = testdb.Job(t, pool, tc.typ, fmt.Sprintf(`{"run_id":"%s"}`, run), &proj, &tc.user)
	}
	var mu sync.Mutex
	ran := map[int64]bool{}
	h := func(_ context.Context, j db.Job) error {
		mu.Lock()
		ran[j.ID] = true
		mu.Unlock()
		return nil
	}
	start(t, pool, queue.Handlers{"release_rollback": h, "release_restore": h}, fastOpts("w"))
	for _, tc := range cases {
		id := jobs[tc.name]
		want := "failed"
		if tc.ok {
			want = "succeeded"
		}
		waitFor(t, tc.name, 10*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == want })
		mu.Lock()
		if ran[id] != tc.ok {
			t.Errorf("%s: handler ran = %v", tc.name, ran[id])
		}
		mu.Unlock()
		var status string
		var code *string
		if err := pool.QueryRow(context.Background(), `SELECT status, error_code FROM release_runs WHERE id = $1`, runs[tc.name]).Scan(&status, &code); err != nil {
			t.Fatal(err)
		}
		if tc.ok && status != "queued" {
			t.Errorf("%s: the run was touched by the queue: %s", tc.name, status)
		}
		if !tc.ok && (status != "failed" || code == nil || *code != "not_allowed") {
			t.Errorf("%s: run %s %v, want failed not_allowed", tc.name, status, code)
		}
	}
}

// A job whose run belongs to another project's slot must not free it: the
// queue only fails a run that is the job's own (same project, same requester).
func TestRefusedReleaseJobLeavesAnotherUsersRunAlone(t *testing.T) {
	pool, _ := testdb.New(t)
	p1 := testdb.Project(t, pool, "p1")
	p2 := testdb.Project(t, pool, "p2")
	dev := testdb.User(t, pool, false)
	admin := testdb.User(t, pool, false)
	testdb.Member(t, pool, p1, dev, "developer")
	testdb.Member(t, pool, p2, admin, "admin")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	app2 := testdb.App(t, pool, p2, "other", 10, "main")
	var run uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by) VALUES ($1, $2, 'rollback_command', 'queued', 'down', $3) RETURNING id`,
		app2, p2, admin).Scan(&run); err != nil {
		t.Fatal(err)
	}
	// The developer queues a job that names the other project's run.
	id := testdb.Job(t, pool, "release_rollback", fmt.Sprintf(`{"run_id":"%s"}`, run), &p1, &dev)
	start(t, pool, queue.Handlers{"release_rollback": func(context.Context, db.Job) error { t.Error("handler ran"); return nil }}, fastOpts("w"))
	waitFor(t, "job failed", 10*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == "failed" })
	if n := testdb.Count(t, pool, `SELECT 1 FROM release_runs WHERE id = $1 AND status = 'queued'`, run); n != 1 {
		t.Fatal("another project's queued run was failed by a refused job")
	}
}

// A refused or failed release action whose requester was deleted (requested_by
// NULL on both the job and the run) must still free the app's slot.
func TestReleaseActionWithDeletedRequesterIsFailed(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	other := testdb.Project(t, pool, "p2")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	app := testdb.App(t, pool, proj, "site", 10, "main")
	appOther := testdb.App(t, pool, other, "site2", 10, "main")
	mk := func(a, p uuid.UUID) uuid.UUID {
		var run uuid.UUID
		if err := pool.QueryRow(context.Background(),
			`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by) VALUES ($1, $2, 'rollback_command', 'queued', 'down', NULL) RETURNING id`,
			a, p).Scan(&run); err != nil {
			t.Fatal(err)
		}
		return run
	}
	run, otherRun := mk(app, proj), mk(appOther, other)
	id := testdb.Job(t, pool, "release_rollback", fmt.Sprintf(`{"run_id":"%s"}`, run), &proj, nil)
	h := func(context.Context, db.Job) error { return queue.Permanent(fmt.Errorf("no requester")) }
	start(t, pool, queue.Handlers{"release_rollback": h}, fastOpts("w"))
	waitFor(t, "job failed", 10*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == "failed" })
	get := func(r uuid.UUID) (string, *string) {
		var s string
		var c *string
		if err := pool.QueryRow(context.Background(), `SELECT status, error_code FROM release_runs WHERE id = $1`, r).Scan(&s, &c); err != nil {
			t.Fatal(err)
		}
		return s, c
	}
	if s, c := get(run); s != "failed" || c == nil {
		t.Fatalf("run %s %v: the slot is still held", s, c)
	}
	if s, _ := get(otherRun); s != "queued" {
		t.Fatalf("another project's run was touched: %s", s)
	}
}
