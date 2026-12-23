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

// A deploy job keeps its deployment row in step: a retry resets it, and a job
// that runs out of attempts fails it, so no deployment is left "deploying".
func TestDeployJobFailureFailsTheDeployment(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	proj := testdb.Project(t, pool, "proj")
	testdb.Installation(t, pool, 5, 50, "acme/site")
	app := testdb.App(t, pool, proj, "web", 50, "main")
	var build, dep uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO builds (app_id, trigger, status) VALUES ($1, 'push', 'succeeded') RETURNING id`, app).Scan(&build); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO deployments (app_id, build_id, trigger, image_ref, status) VALUES ($1, $2, 'push', 'x', 'deploying') RETURNING id`, app, build).Scan(&dep); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO deployment_log_lines (deployment_id, seq, ts, line) VALUES ($1, 0, now(), 'old attempt')`, dep); err != nil {
		t.Fatal(err)
	}
	id := testdb.Job(t, pool, "deploy", fmt.Sprintf(`{"deployment_id":%q}`, dep), &proj, nil)
	var mu sync.Mutex
	calls := 0
	h := queue.Handlers{"deploy": func(context.Context, db.Job) error {
		mu.Lock()
		calls++
		mu.Unlock()
		return fmt.Errorf("daemon unreachable")
	}}
	start(t, pool, h, fastOpts("w1"))
	waitFor(t, "the deploy job to fail", 5*time.Second, func() bool { return testdb.GetJob(t, pool, id).Status == "failed" })
	var status, msg string
	if err := pool.QueryRow(ctx, `SELECT status, error FROM deployments WHERE id = $1`, dep).Scan(&status, &msg); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || msg != "The deployment could not run after several attempts" {
		t.Fatalf("deployment = %s %q", status, msg)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM deployment_log_lines WHERE line = 'old attempt'`); n != 0 {
		t.Fatal("a retry must clear the old attempt's log")
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 3 {
		t.Fatalf("handler ran %d times, want 3 attempts", calls)
	}
}
