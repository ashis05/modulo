//go:build integration

package releasectl

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestRecoverFailsInterruptedActionsAndStartsTheAppsAgain(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	run, _ := e.restoreRun(snap, e.admin)
	e.exec(`UPDATE release_runs SET status = 'running', started_at = now() WHERE id = $1`, run)
	// The agent died after it stopped the apps, and had recorded them.
	e.exec(`UPDATE release_runs SET apps_stopped = ARRAY[$2::uuid, $3::uuid] WHERE id = $1`, run, e.web.id, e.worker.id)
	e.fake.Containers[e.web.container].Running = false
	e.fake.Containers[e.worker.container].Running = false
	e.fake.Calls = nil
	e.fake.ExecCalls = nil

	Recover(context.Background(), e.d)

	s := e.state(run)
	if s.status != "failed" || s.codeStr() != "interrupted" || s.finished == nil {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s was not started again", c)
		}
	}
	helper := "Remove modulo-restore-" + strings.ReplaceAll(run.String(), "-", "")[:20]
	if e.callIndex(helper) < 0 || e.callIndex(helper) > e.callIndex("StartContainer") {
		t.Fatalf("the helper was not removed before the apps started: %v", e.fake.Calls)
	}
	e.noAdminRoleChange(t)
	// The slot is free: another action can be queued for the app.
	e.rollbackRun(e.admin)
}

func TestRecoverLeavesRunningAppsQueuedRowsAndFinishedRowsAlone(t *testing.T) {
	e := newEnv(t)
	rb, _ := e.rollbackRun(e.admin)
	e.exec(`UPDATE release_runs SET status = 'running', started_at = now() WHERE id = $1`, rb)
	other := e.worker.id
	var queued uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by) VALUES ($1, $2, 'rollback_command', 'queued', 'x', $3) RETURNING id`,
		other, e.proj, e.admin).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	e.fake.Calls = nil

	Recover(context.Background(), e.d)

	if s := e.state(rb); s.status != "failed" || s.codeStr() != "interrupted" {
		t.Fatalf("rollback run = %+v %s", s, s.codeStr())
	}
	if s := e.state(queued); s.status != "queued" {
		t.Fatalf("a queued run was touched: %+v", s)
	}
	// A rollback command never stops an app, so nothing is started.
	if e.calls("StartContainer") != 0 || e.calls("Stop") != 0 {
		t.Fatalf("calls: %v", e.fake.Calls)
	}
	// Release runs are the deploy package's: not touched here.
	if n := e.count(`SELECT 1 FROM release_runs WHERE kind = 'release'`); n != 0 {
		t.Fatal("unexpected release run")
	}
}

// Recovery starts exactly the apps the run recorded. The worker was stopped by an
// admin by hand (not by the restore), so it stays stopped.
func TestRecoverStartsOnlyTheAppsTheRestoreStopped(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	run, _ := e.restoreRun(snap, e.admin)
	e.exec(`UPDATE release_runs SET status = 'running', started_at = now(), apps_stopped = ARRAY[$2::uuid] WHERE id = $1`, run, e.web.id)
	e.fake.Containers[e.web.container].Running = false
	e.fake.Containers[e.worker.container].Running = false
	e.fake.Calls = nil

	Recover(context.Background(), e.d)

	if !e.fake.Containers[e.web.container].Running {
		t.Fatal("the recorded app was not started")
	}
	if e.fake.Containers[e.worker.container].Running {
		t.Fatal("an app the restore never stopped was started")
	}
	if e.calls("StartContainer "+e.worker.container) != 0 {
		t.Fatalf("calls: %v", e.fake.Calls)
	}
}
