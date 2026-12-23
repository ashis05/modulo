//go:build integration

package releasectl

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"github.com/google/uuid"
)

// noAdminRoleChange fails when the agent touched any role (ALTER ROLE ...) in the
// database container. The restore logs in as the app and never changes a role.
func (e *env) noAdminRoleChange(t *testing.T) {
	t.Helper()
	for _, c := range e.fake.ExecCalls {
		if strings.Contains(strings.ToUpper(c.Stdin), "ALTER ROLE") || strings.Contains(strings.ToUpper(c.Stdin), "PASSWORD") {
			t.Fatalf("a role was changed in the database container: %q", c.Stdin)
		}
	}
}

// lastCallIndex is the position of the last recorded call with this prefix, or -1.
func (e *env) lastCallIndex(prefix string) int {
	for i := len(e.fake.Calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(e.fake.Calls[i], prefix) {
			return i
		}
	}
	return -1
}

// assertStartedAgain: the apps were stopped for the restore, are running again, and
// the restore helper never ran.
func (e *env) assertStartedAgain(t *testing.T, helperRan bool) {
	t.Helper()
	if (e.calls("RunOneShotStream modulo-restore-") != 0) != helperRan {
		t.Fatalf("the restore helper ran (or did not) unexpectedly: %v", e.fake.Calls)
	}
	e.noAdminRoleChange(t)
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s was left stopped", c)
		}
	}
}

func TestRestoreSucceedsWithTheAppsStoppedAndStartedAgain(t *testing.T) {
	e := newEnv(t)
	old := randBytes(3000)
	snap := e.takeSnapshot(old)
	e.mu.Lock()
	e.payload = randBytes(5000) // the data as it is now: the safety copy
	e.mu.Unlock()
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	s := e.state(run)
	if s.status != "succeeded" || s.code != nil || s.started == nil || s.finished == nil {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	// The helper got the app's password line and then exactly the snapshot's archive.
	var helper *dockerx.FakeOneShot
	for i := range e.fake.OneShotStreamCalls {
		if strings.HasPrefix(e.fake.OneShotStreamCalls[i].Spec.Name, "modulo-restore-") {
			helper = &e.fake.OneShotStreamCalls[i]
		}
	}
	if helper == nil {
		t.Fatal("no restore helper ran")
	}
	nl := bytes.IndexByte(helper.Stdin, '\n')
	pw, archive := string(helper.Stdin[:nl]), helper.Stdin[nl+1:]
	if !bytes.Equal(archive, old) {
		t.Fatalf("the helper was fed %d bytes, want the %d-byte snapshot", len(archive), len(old))
	}
	spec := helper.Spec
	if p := dockerx.DumpHelperHardeningProblems(spec); len(p) > 0 || len(spec.Mounts) > 0 || len(spec.Env) > 0 {
		t.Fatalf("helper hardening: %v %+v", p, spec)
	}
	if spec.Network != "proj_"+e.proj.String() || spec.Image != e.helperImage(t) {
		t.Fatalf("helper network/image: %+v", spec)
	}
	script := strings.Join(spec.Cmd, " ")
	for _, want := range []string{"pg_restore", "--clean", "--if-exists", "--exit-on-error", "-U app", "BEGIN;", "COMMIT;", "DROP SCHEMA", "modulo_foreign_objects"} {
		if !strings.Contains(script, want) {
			t.Fatalf("restore script lacks %s", want)
		}
	}
	// The restore is the app's login: its sealed password on stdin, no superuser role
	// anywhere in the helper's command, no --role, and no role change in the database.
	if pw != appPassword || spec.Cmd[len(spec.Cmd)-1] != dbSlug || strings.Contains(script, pw) {
		t.Fatalf("helper args: %v", spec.Cmd)
	}
	for _, bad := range []string{"--role", "modulo_admin", "_admin"} {
		if strings.Contains(script, bad) || strings.Contains(strings.Join(spec.Cmd, " "), bad) {
			t.Fatalf("the restore command mentions %q", bad)
		}
	}
	e.noAdminRoleChange(t)
	// Every linked app stopped before the restore and started after it.
	iStopW, iStopK := e.callIndex("Stop "+e.web.container), e.callIndex("Stop "+e.worker.container)
	iRun := e.callIndex("RunOneShotStream modulo-restore-")
	iStartW, iStartK := e.callIndex("StartContainer "+e.web.container), e.callIndex("StartContainer "+e.worker.container)
	if iStopW < 0 || iStopK < 0 || iRun < 0 || iStartW < 0 || iStartK < 0 || iStopW > iRun || iStopK > iRun || iStartW < iRun || iStartK < iRun {
		t.Fatalf("order wrong: %v", e.fake.Calls)
	}
	if iStopW > iStopK {
		t.Fatalf("the requesting app is not stopped first: %v", e.fake.Calls)
	}
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s is not running", c)
		}
	}
	// The safety copy exists, is a pre_restore snapshot and is tied to the run.
	if n := e.count(`SELECT 1 FROM release_snapshots WHERE kind = 'pre_restore' AND status = 'ready' AND release_run_id = $1`, run); n != 1 {
		t.Fatalf("safety copies = %d", n)
	}
	// And it was taken AFTER every app was stopped (no write can land between the
	// copy and the stop), and before the restore.
	if i := e.lastCallIndex("RunOneShotStream modulo-snap-"); i < 0 || i < iStopW || i < iStopK || i > iRun {
		t.Fatalf("the safety copy is not between the stops and the restore: %v", e.fake.Calls)
	}
	if got := e.state(run); got.status != "succeeded" {
		t.Fatal("run not succeeded")
	}
	if n := e.count(`SELECT 1 FROM release_runs WHERE id = $1 AND cardinality(apps_stopped) = 2`, run); n != 1 {
		t.Fatalf("recorded stopped apps = %d", n)
	}
	log := e.log(run)
	for _, want := range []string{"Saved a copy of the current data", "Stopping web", "Stopping worker", "is back to how it was", "Started web again", "Started worker again"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
	e.noSecrets(run)
	if n := e.count(`SELECT 1 FROM audit_log WHERE action = 'release.restore' AND actor_id = $1 AND metadata->>'result' = 'succeeded' AND metadata->>'snapshot_id' = $2 AND metadata->>'safety_snapshot_id' IS NOT NULL AND (metadata->>'apps_stopped')::int = 2`, e.admin, snap.String()); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
	// A replay does nothing.
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if n := e.calls("RunOneShotStream modulo-restore-"); n != 1 {
		t.Fatalf("restore ran %d times", n)
	}
}

func (e *env) helperImage(t *testing.T) string {
	var img string
	if err := e.pool.QueryRow(context.Background(), `SELECT image_ref FROM databases WHERE id = $1`, e.dbid).Scan(&img); err != nil {
		t.Fatal(err)
	}
	return img
}

func TestFailedRestoreStartsTheAppsAndReportsACode(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.restoreExit = 43
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "restore_failed" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s was left stopped", c)
		}
	}
	e.noAdminRoleChange(t)
	if !strings.Contains(e.log(run), "previous data is still in place") {
		t.Fatalf("log:\n%s", e.log(run))
	}
	e.noSecrets(run)
}

func TestRestoreIsRefusedWhenTheSafetyCopyFails(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.mu.Lock()
	e.dumpExit = 1 // pg_dump fails from now on
	e.mu.Unlock()
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "safety_copy" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	// The apps were stopped first (the copy is taken with nothing writing), then started again.
	if e.calls("Stop ") != 2 || e.calls("StartContainer") != 2 {
		t.Fatalf("calls: %v", e.fake.Calls)
	}
	e.assertStartedAgain(t, false)
}

func TestRestoreIsRefusedWhenTheSafetyCopyIsSkipped(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.mu.Lock()
	e.payload = bytes.Repeat([]byte{7}, 2<<20) // over the 1 MiB cap: skipped, not failed
	e.mu.Unlock()
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "safety_copy" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	// The apps were stopped first (the copy is taken with nothing writing), then started again.
	if e.calls("Stop ") != 2 || e.calls("StartContainer") != 2 {
		t.Fatalf("calls: %v", e.fake.Calls)
	}
	e.assertStartedAgain(t, false)
}

// assertUntouched: nothing was stopped, no helper ran, no role was changed.
func (e *env) assertUntouched(t *testing.T) {
	t.Helper()
	if e.calls("Stop ") != 0 || e.calls("StartContainer") != 0 || e.calls("RunOneShotStream modulo-restore-") != 0 {
		t.Fatalf("something was touched: %v", e.fake.Calls)
	}
	e.noAdminRoleChange(t)
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s was stopped", c)
		}
	}
}

func TestRestoreRefusesASnapshotThatIsNotThisApps(t *testing.T) {
	t.Run("another app of the project", func(t *testing.T) {
		e := newEnv(t)
		// The worker's own snapshot of the shared database.
		r, err := e.snaps.TakeForRelease(context.Background(), uuid.Nil, e.worker.id, e.dbid)
		if err != nil || !r.Ready() {
			t.Fatal(err)
		}
		// A run of the web app naming it: the database's composite foreign key already
		// refuses this row, so the agent never meets it.
		_, err = e.pool.Exec(context.Background(),
			`INSERT INTO release_runs (app_id, project_id, kind, status, requested_by, snapshot_id) VALUES ($1, $2, 'restore', 'queued', $3, $4)`, e.web.id, e.proj, e.admin, r.ID)
		if err == nil {
			t.Fatal("a run naming another app's snapshot was accepted")
		}
	})
	t.Run("a database no longer linked to the app", func(t *testing.T) {
		e := newEnv(t)
		snap := e.takeSnapshot(randBytes(2000))
		e.exec(`DELETE FROM database_links WHERE app_id = $1`, e.web.id)
		run, job := e.restoreRun(snap, e.admin)
		_ = e.svc.Restore(context.Background(), job)
		if s := e.state(run); s.status != "failed" || s.codeStr() != "not_found" {
			t.Fatalf("run = %+v %s", s, s.codeStr())
		}
		e.assertUntouched(t)
	})
	t.Run("the requester is only a developer", func(t *testing.T) {
		e := newEnv(t)
		snap := e.takeSnapshot(randBytes(2000))
		run, job := e.restoreRun(snap, e.dev)
		_ = e.svc.Restore(context.Background(), job)
		if s := e.state(run); s.status != "failed" || s.codeStr() != "not_allowed" {
			t.Fatalf("run = %+v %s", s, s.codeStr())
		}
		e.assertUntouched(t)
	})
}

func TestRestoreRefusesACorruptSnapshotBeforeStoppingAnything(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(3000))
	files, _ := filepath.Glob(filepath.Join(e.dir, "*.dump.age"))
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	b, _ := os.ReadFile(files[0])
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(files[0], b, 0o600); err != nil {
		t.Fatal(err)
	}
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "snapshot_corrupt" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	e.assertUntouched(t)
	// The safety copy was not taken either: nothing was done on a bad file.
	if n := e.count(`SELECT 1 FROM release_snapshots WHERE kind = 'pre_restore'`); n != 0 {
		t.Fatalf("safety copies = %d", n)
	}
}

func TestRestoreRefusesAnotherPostgresMajor(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.exec(`UPDATE release_snapshots SET pg_major = 17 WHERE id = $1`, snap)
	run, job := e.restoreRun(snap, e.admin)
	_ = e.svc.Restore(context.Background(), job)
	if s := e.state(run); s.status != "failed" || s.codeStr() != "pg_major" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	e.assertUntouched(t)
}

func TestRestoreWaitsForSessionsAndGivesUp(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.mu.Lock()
	e.sessions = "2\n"
	e.mu.Unlock()
	run, job := e.restoreRun(snap, e.admin)
	_ = e.svc.Restore(context.Background(), job)
	if s := e.state(run); s.status != "failed" || s.codeStr() != "db_in_use" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	// The apps were stopped for the wait and are started again; no helper ran.
	if e.calls("RunOneShotStream modulo-restore-") != 0 {
		t.Fatal("restore ran with sessions connected")
	}
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s was left stopped", c)
		}
	}
	e.noAdminRoleChange(t)
	// The safety copy is only taken once the sessions have ended.
	if e.calls("RunOneShotStream modulo-snap-") != 1 {
		t.Fatalf("a safety copy was taken with sessions connected: %v", e.fake.Calls)
	}
}

func TestAppsAreStartedAgainAfterACancelledRestore(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.onRestore = func(c context.Context, _ dockerx.FakeOneShot) (int, error) {
		cancel() // the agent is shutting down in the middle of the restore
		<-c.Done()
		return 0, c.Err()
	}
	e.mu.Unlock()
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(ctx, job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "cancelled" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s was left stopped after a cancel", c)
		}
	}
	e.noAdminRoleChange(t)
}

func TestRestoreTimeout(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.svc.RestoreDeadline = 50 * 1e6 // 50 ms
	e.mu.Lock()
	e.onRestore = func(c context.Context, _ dockerx.FakeOneShot) (int, error) {
		<-c.Done()
		return 0, nil // the fake turns a ended deadline into ErrOneShotDeadline
	}
	e.mu.Unlock()
	run, job := e.restoreRun(snap, e.admin)
	_ = e.svc.Restore(context.Background(), job)
	if s := e.state(run); s.status != "timed_out" || s.codeStr() != "timed_out" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	for _, c := range []string{e.web.container, e.worker.container} {
		if !e.fake.Containers[c].Running {
			t.Fatalf("%s was left stopped", c)
		}
	}
}

func TestRestoreIsBusyDuringADeployOfALinkedApp(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.exec(`INSERT INTO deployments (app_id, build_id, trigger, status, image_ref) SELECT $1, build_id, 'push', 'queued', 'x' FROM deployments WHERE app_id = $1 LIMIT 1`, e.web.id)
	// Insert for the worker instead: the restore must also wait for apps it does not
	// belong to.
	e.exec(`DELETE FROM deployments WHERE status = 'queued'`)
	e.exec(`INSERT INTO deployments (app_id, build_id, trigger, status, image_ref) SELECT $1, build_id, 'push', 'queued', 'x' FROM deployments WHERE app_id = $2 LIMIT 1`, e.worker.id, e.web.id)
	run, job := e.restoreRun(snap, e.admin)
	_ = e.svc.Restore(context.Background(), job)
	if s := e.state(run); s.status != "failed" || s.codeStr() != "busy" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	e.assertUntouched(t)
}

func TestRestoreJobForAnotherRunKindIsPermanent(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	run, _ := e.restoreRun(snap, e.admin)
	if err := e.svc.Rollback(context.Background(), e.job("release_rollback", run, e.admin)); !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	if s := e.state(run); s.status != "queued" {
		t.Fatal("the run was touched")
	}
}

// The restore script reports the foreign-objects exit code as its own fixed error;
// the previous data is untouched and the apps run again.
func TestRestoreRefusesADatabaseWithObjectsTheAppDoesNotOwn(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.restoreExit = exitForeignObjects
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "foreign_objects" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	if !strings.Contains(e.log(run), "Nothing was changed") {
		t.Fatalf("log:\n%s", e.log(run))
	}
	e.assertStartedAgain(t, true) // the helper ran and reported exit 44
}

// A panic inside the restore closes the run (failed, internal) and the deferred
// start still brings the apps back.
func TestRestorePanicClosesTheRunAndStartsTheApps(t *testing.T) {
	e := newEnv(t)
	snap := e.takeSnapshot(randBytes(2000))
	e.svc.Snaps = panicSnaps{e.snaps}
	run, job := e.restoreRun(snap, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "internal" || s.finished == nil {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	e.assertStartedAgain(t, false)
	// The slot is free again.
	e.rollbackRun(e.admin)
}

type panicSnaps struct{ *snapshot.Manager }

func (panicSnaps) TakeForRestore(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (snapshot.Result, error) {
	panic("boom")
}
