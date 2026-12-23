//go:build integration

package obs

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// Each rule of the sweeper against a real database, with a clock passed in.
func TestSweepRulesAgainstTheDatabase(t *testing.T) {
	f := setup(t, config.Config{})
	ctx := context.Background()
	pool := f.d.Pool
	now := time.Now()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(kind, status string, created time.Time, lastSeen *time.Time, input bool) uuid.UUID {
		t.Helper()
		var id uuid.UUID
		var in []byte
		var user any = f.user
		if kind == "tail" {
			user = nil // the per-user tail limit would refuse four open tails
		}
		if input {
			in = []byte{1, 2, 3}
		}
		if err := pool.QueryRow(ctx, `INSERT INTO obs_requests (project_id, app_id, user_id, kind, status, created_at, last_seen_at, sealed_input)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`, f.project, f.app, user, kind, status, created, lastSeen, in).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	status := func(id uuid.UUID) (st, code string, hasInput bool) {
		t.Helper()
		var c *string
		if err := pool.QueryRow(ctx, `SELECT status, error_code, sealed_input IS NOT NULL FROM obs_requests WHERE id = $1`, id).Scan(&st, &c, &hasInput); err != nil {
			t.Fatal(err)
		}
		if c != nil {
			code = *c
		}
		return
	}
	exists := func(id uuid.UUID) bool {
		return testdb.Count(t, pool, "SELECT 1 FROM obs_requests WHERE id = '"+id.String()+"'") == 1
	}

	// Tails: fresh stays, 40 s unseen ends (expired), 31 minutes old ends (timeout).
	ago := func(d time.Duration) *time.Time { x := now.Add(-d); return &x }
	fresh := insert("tail", "running", now.Add(-5*time.Minute), ago(5*time.Second), false)
	stale := insert("tail", "running", now.Add(-5*time.Minute), ago(40*time.Second), false)
	old := insert("tail", "running", now.Add(-31*time.Minute), ago(2*time.Second), false)
	queuedStale := insert("tail", "queued", now.Add(-2*time.Minute), nil, false)
	notTail := insert("logs", "running", now.Add(-31*time.Minute), nil, false)
	// Inputs older than 10 minutes are nulled; newer ones stay.
	oldInput := insert("logs", "done", now.Add(-11*time.Minute), nil, true)
	newInput := insert("logs", "queued", now.Add(-time.Minute), nil, true)
	// Requests over 30 days are deleted (with their results).
	ancient := insert("logs", "done", now.Add(-31*24*time.Hour), nil, false)
	recent := insert("logs", "done", now.Add(-29*24*time.Hour), nil, false)
	// Results: one expired, one fresh.
	exec(`INSERT INTO obs_results (request_id, seq, sealed_body, expires_at) VALUES ($1, 0, '\x01', $2), ($1, 1, '\x01', $3)`,
		recent, now.Add(-time.Second), now.Add(time.Minute))
	// Crash rows: old lines nulled, very old rows deleted.
	ev := func(at time.Time) {
		exec(`INSERT INTO app_runtime_events (project_id, app_id, container_name, kind, occurred_at, last_lines) VALUES ($1, $2, 'modulo-x-12345678', 'exit', $3, 'secretish line')`, f.project, f.app, at)
	}
	ev(now.Add(-time.Hour))
	ev(now.Add(-31 * 24 * time.Hour))
	ev(now.Add(-91 * 24 * time.Hour))
	// Jobs: only finished logs_query, metrics_query and logs_tail jobs older than a day go.
	job := func(typ, st string, finished *time.Time) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO jobs (type, status, finished_at) VALUES ($1, $2, $3) RETURNING id`, typ, st, finished).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	dayOld, fresh1 := now.Add(-25*time.Hour), now.Add(-23*time.Hour)
	goneJobs := []int64{
		job("logs_query", "succeeded", &dayOld), job("metrics_query", "failed", &dayOld),
		job("logs_tail", "cancelled", &dayOld), job("logs_query", "failed", &dayOld),
	}
	keptJobs := []int64{
		job("logs_query", "succeeded", &fresh1),  // under a day
		job("deploy", "succeeded", &dayOld),      // another type
		job("prune_registry", "failed", &dayOld), // another type
		job("logs_query", "queued", nil),         // not finished
		job("metrics_query", "running", nil),     // not finished
	}
	jobExists := func(id int64) bool {
		return testdb.Count(t, pool, "SELECT 1 FROM jobs WHERE id = "+strconv.FormatInt(id, 10)) == 1
	}

	if _, err := SweepOnce(ctx, f.d.Q, now); err != nil {
		t.Fatal(err)
	}

	if st, _, _ := status(fresh); st != "running" {
		t.Errorf("a tail seen 5 s ago was ended: %s", st)
	}
	if st, code, _ := status(stale); st != "ended" || code != contracts.ObsErrExpired {
		t.Errorf("stale tail: %s %s", st, code)
	}
	if st, code, _ := status(old); st != "ended" || code != contracts.ObsErrTimeout {
		t.Errorf("over-age tail: %s %s", st, code)
	}
	if st, _, _ := status(queuedStale); st != "ended" {
		t.Errorf("queued tail never picked up: %s", st)
	}
	if st, _, _ := status(notTail); st != "running" {
		t.Errorf("a non-tail request was ended: %s", st)
	}
	if _, _, in := status(oldInput); in {
		t.Error("old sealed input kept")
	}
	if _, _, in := status(newInput); !in {
		t.Error("recent sealed input nulled")
	}
	if exists(ancient) || !exists(recent) {
		t.Errorf("30-day rule: ancient=%v recent=%v", exists(ancient), exists(recent))
	}
	if n := testdb.Count(t, pool, "SELECT 1 FROM obs_results"); n != 1 {
		t.Errorf("results left: %d", n)
	}
	var withLines, rows int
	_ = pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE last_lines IS NOT NULL), count(*) FROM app_runtime_events`).Scan(&withLines, &rows)
	if rows != 2 || withLines != 1 {
		t.Errorf("crash rows %d with lines %d, want 2 and 1", rows, withLines)
	}
	for _, id := range goneJobs {
		if jobExists(id) {
			t.Errorf("old finished obs job %d kept", id)
		}
	}
	for _, id := range keptJobs {
		if !jobExists(id) {
			t.Errorf("job %d must not be swept", id)
		}
	}

	// A restart: whatever was running is ended with agent_restart; queued stays.
	q := insert("logs", "queued", now, nil, false)
	n, err := f.d.Q.EndRunningObsRequestsAtStart(ctx, now.Add(time.Second))
	if err != nil || n < 1 {
		t.Fatalf("start sweep: %d %v", n, err)
	}
	if st, code, _ := status(fresh); st != "ended" || code != contracts.ObsErrAgentRestart {
		t.Errorf("running at start: %s %s", st, code)
	}
	if st, _, _ := status(q); st != "queued" {
		t.Errorf("a queued request must stay queued: %s", st)
	}
}
