//go:build integration

package snapshot

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// The wait for the dump slot is bounded: past it the snapshot fails "busy".
func TestSemaphoreWaitIsBounded(t *testing.T) {
	e := newEnv(t)
	old := semWaitFn
	semWaitFn = func() time.Duration { return 50 * time.Millisecond }
	defer func() { semWaitFn = old }()
	e.m.Sem <- struct{}{} // another dump holds the slot
	_, err := e.take(e.dbid, contracts.SnapshotPreRelease)
	var se *Error
	if !errors.As(err, &se) || se.Code != contracts.BackupErrBusy {
		t.Fatalf("err = %v", err)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots`); n != 0 {
		t.Fatalf("rows written for a snapshot that never started: %d", n)
	}
}

// A database over the cap is remembered for an hour: the second take does not dump.
func TestTooLargeIsRememberedForAnHour(t *testing.T) {
	e := newEnv(t)
	e.m.cfg.MaxBytes = 1000
	r, err := e.take(e.dbid, contracts.SnapshotPreRelease)
	if err != nil || r.Skip != SkipTooLarge {
		t.Fatalf("first: %+v %v", r, err)
	}
	calls := len(e.fake.OneShotStreamCalls)
	r, err = e.take(e.dbid, contracts.SnapshotPreRelease)
	if err != nil || r.Skip != SkipTooLarge || len(e.fake.OneShotStreamCalls) != calls {
		t.Fatalf("second: %+v %v, dumps %d -> %d", r, err, calls, len(e.fake.OneShotStreamCalls))
	}
	// After the hour it dumps again (and, now under the cap, succeeds).
	base := time.Now()
	nowFn = func() time.Time { return base.Add(2 * time.Hour) }
	defer func() { nowFn = time.Now }()
	e.m.cfg.MaxBytes = 1 << 20
	if r, err = e.take(e.dbid, contracts.SnapshotPreRelease); err != nil || !r.Ready() {
		t.Fatalf("third: %+v %v", r, err)
	}
}

// Making room prefers the same project, and a pre_release take never prunes a
// pre_restore safety copy (of any project).
func TestMakeRoomIsFair(t *testing.T) {
	e := newEnv(t)
	e.payload = randBytes(600)
	e.m.cfg.MaxBytes = 1000
	// Project B has a database with two pre_restore copies (prunable by count).
	projB := testdb.Project(t, e.pool, "proj-b-"+uuid.NewString()[:8])
	appB := testdb.App(t, e.pool, projB, "web-b", 1, "main")
	saved := e.proj
	e.proj = projB
	dbB := e.newDatabase("b-pg", "postgres")
	e.proj = saved
	takeB := func(kind contracts.SnapshotKind) Result {
		r, err := e.m.Take(context.Background(), Request{DatabaseID: dbB, AppID: appB, Kind: kind})
		if err != nil || !r.Ready() {
			t.Fatalf("take B: %+v %v", r, err)
		}
		time.Sleep(2 * time.Millisecond)
		return r
	}
	b1, b2 := takeB(contracts.SnapshotPreRestore), takeB(contracts.SnapshotPreRestore)
	// Project A has two pre_release copies, oldest after B's.
	a1, a2 := e.mustTake(e.dbid), e.mustTake(e.dbid)
	// Budget: no room for a third.
	e.m.cfg.BudgetBytes = a1.Bytes*4 + 999
	a3 := e.mustTake(e.dbid)
	if a3.Pruned != 1 || e.status(a1.ID) != "pruned" {
		t.Fatalf("A's own oldest should go first: pruned %d, a1 %s", a3.Pruned, e.status(a1.ID))
	}
	if e.status(b1.ID) != "ready" || e.status(b2.ID) != "ready" || e.status(a2.ID) != "ready" {
		t.Fatalf("b1 %s b2 %s a2 %s", e.status(b1.ID), e.status(b2.ID), e.status(a2.ID))
	}
	// Now A has a2, a3 (pre_release, 2 of kind) and tries again with the same
	// budget: its own pre_release is pruned again, B's safety copies stay.
	a4 := e.mustTake(e.dbid)
	if e.status(b1.ID) != "ready" || e.status(b2.ID) != "ready" || a4.Pruned < 1 {
		t.Fatalf("B's pre_restore copies were pruned for a pre_release: b1 %s b2 %s", e.status(b1.ID), e.status(b2.ID))
	}
	// A database with only one pre_release copy and nothing prunable in its own
	// project: other projects' pre_restore still stay, so the take is skipped.
	e.m.cfg.BudgetBytes = b1.Bytes*3 + 999
	c := e.newDatabase("c-pg", "postgres")
	r, err := e.take(c, contracts.SnapshotPreRelease)
	if err != nil || r.Skip != SkipBudget {
		t.Fatalf("expected a budget skip, got %+v %v", r, err)
	}
	if e.status(b1.ID) != "ready" || e.status(b2.ID) != "ready" {
		t.Fatal("a pre_restore copy was pruned to make room for a pre_release one")
	}
}

// A queued rollback or restore older than 30 minutes with no live job is failed;
// one with a queued job, or a young one, is left alone.
func TestSweepStaleQueuedActions(t *testing.T) {
	e := newEnv(t)
	user := testdb.User(t, e.pool, false)
	mk := func(slug string, age string) uuid.UUID {
		a := testdb.App(t, e.pool, e.proj, slug, 1, "main")
		var id uuid.UUID
		if err := e.pool.QueryRow(context.Background(),
			`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by, created_at)
			 VALUES ($1, $2, 'rollback_command', 'queued', 'down', $3, now() - $4::interval) RETURNING id`, a, e.proj, user, age).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stale, young, hasJob := mk("stale", "2 hours"), mk("young", "5 minutes"), mk("hasjob", "2 hours")
	testdb.Job(t, e.pool, "release_rollback", `{"run_id":"`+hasJob.String()+`"}`, &e.proj, &user)
	if n := SweepStaleActions(context.Background(), e.d); n != 1 {
		t.Fatalf("swept %d, want 1", n)
	}
	st := func(id uuid.UUID) string {
		var s string
		_ = e.pool.QueryRow(context.Background(), `SELECT status FROM release_runs WHERE id = $1`, id).Scan(&s)
		return s
	}
	if st(stale) != "failed" || st(young) != "queued" || st(hasJob) != "queued" {
		t.Fatalf("stale %s young %s hasjob %s", st(stale), st(young), st(hasJob))
	}
}
