//go:build integration

package db_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

// Migration 00020: the release command columns, release_runs,
// release_log_lines, release_snapshots and the two approval kinds. One test per
// CHECK, then up, down, up again with data.

func fileName(n int) string { return fmt.Sprintf("%08x-0000-4000-8000-000000000000.dump.age", n) }

const insSnap = `INSERT INTO release_snapshots (database_id, app_id, project_id, release_run_id, kind, status, bytes, plain_bytes, sha256, key_id, pg_major, file_name, pruned_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`

const key12 = "0123456789ab"

func (f *fix17) readySnap(db, app, project uuid.UUID, kind string, n int) error {
	return f.exec(insSnap, db, app, project, nil, kind, "ready", 100, 90, hash64, key12, 18, fileName(n), nil)
}

func TestMigration20AppColumns(t *testing.T) {
	f := newFix17(t)
	app := f.app(f.project(), "web")
	set := func(col string, v any) error {
		return f.exec(`UPDATE apps SET `+col+` = $1 WHERE id = $2`, v, app)
	}
	for _, col := range []string{"release_command", "rollback_command"} {
		f.must(`UPDATE apps SET `+col+` = 'npx prisma migrate deploy' WHERE id = $1`, app)
		f.must(`UPDATE apps SET `+col+` = NULL WHERE id = $1`, app)
		f.must(`UPDATE apps SET `+col+` = $1 WHERE id = $2`, strings.Repeat("a", 1024), app)
		refused(t, col+" 1025", set(col, strings.Repeat("a", 1025)), "apps_"+col+"_ok")
		refused(t, col+" empty", set(col, ""), "apps_"+col+"_ok")
		refused(t, col+" spaces", set(col, "   "), "apps_"+col+"_ok")
		refused(t, col+" newline", set(col, "a\nb"), "apps_"+col+"_ok")
		refused(t, col+" CR", set(col, "a\rb"), "apps_"+col+"_ok")
		refused(t, col+" ESC", set(col, "a\x1b[31mb"), "apps_"+col+"_ok")
		refused(t, col+" DEL", set(col, "a\x7fb"), "apps_"+col+"_ok")
		refused(t, col+" C1", set(col, "a\u0085b"), "apps_"+col+"_ok")
		refused(t, col+" tab", set(col, "a\tb"), "apps_"+col+"_ok")
		f.must(`UPDATE apps SET `+col+` = $1 WHERE id = $2`, "echo é && true # ünïcode is fine", app)
	}
}

func TestMigration20Timeout(t *testing.T) {
	f := newFix17(t)
	app := f.app(f.project(), "web")
	if n := testdb.Count(t, f.pool, `SELECT 1 FROM apps WHERE id = $1 AND release_timeout_seconds = 600 AND release_command IS NULL AND rollback_command IS NULL`, app); n != 1 {
		t.Fatal("defaults wrong")
	}
	for _, v := range []int{30, 600, 1800} {
		f.must(`UPDATE apps SET release_timeout_seconds = $1 WHERE id = $2`, v, app)
	}
	for _, v := range []int{0, 29, 1801} {
		refused(t, fmt.Sprint("timeout ", v), f.exec(`UPDATE apps SET release_timeout_seconds = $1 WHERE id = $2`, v, app), "apps_release_timeout_ok")
	}
	refused(t, "null timeout", f.exec(`UPDATE apps SET release_timeout_seconds = NULL WHERE id = $1`, app), "")
}

func TestMigration20ManagedFields(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	app := f.app(p, "web")
	src := f.source(p, 100)
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{root,port,health,health_timeout,memory,cpu,read_only,databases,release,release_timeout,rollback}' WHERE id = $2`, src, app)
	refused(t, "unknown", f.exec(`UPDATE apps SET managed_fields = '{release,release_command}' WHERE id = $1`, app), "apps_managed_fields_known")
	refused(t, "column name", f.exec(`UPDATE apps SET managed_fields = '{rollback_command}' WHERE id = $1`, app), "apps_managed_fields_known")
}

const insRun = `INSERT INTO release_runs (app_id, project_id, kind, status, deployment_id, command, snapshot_id, log_from_seq, log_to_seq, finished_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`

func TestMigration20Runs(t *testing.T) {
	f := newFix17(t)
	p, q := f.project(), f.project()
	app := f.app(p, "web")
	other := f.app(q, "other")
	dep := f.deployment(app)
	otherDep := f.deployment(other)
	ins := func(proj uuid.UUID, a uuid.UUID, kind, status string, d, cmd, snap, from, to any, fin any) error {
		return f.exec(insRun, a, proj, kind, status, d, cmd, snap, from, to, fin)
	}
	fin := func(status string) any {
		if status == "queued" || status == "running" {
			return nil
		}
		return "2026-01-01T00:00:00Z"
	}
	// Valid ones.
	f.must(`INSERT INTO release_runs (app_id, project_id, kind, status, deployment_id, command, log_from_seq) VALUES ($1, $2, 'release', 'running', $3, 'x', 0)`, app, p, dep)
	if err := ins(p, app, "release", "succeeded", dep, "x", nil, 0, 9, fin("succeeded")); err != nil {
		t.Fatal(err)
	}
	for _, st := range []string{"failed", "timed_out", "cancelled", "skipped"} {
		if err := ins(p, app, "release", st, dep, "x", nil, nil, nil, fin(st)); err != nil {
			t.Fatal(st, err)
		}
	}
	f.must(`INSERT INTO release_runs (app_id, project_id, kind, command) VALUES ($1, $2, 'rollback_command', 'npx knex migrate:down')`, app, p)

	refused(t, "release without deployment", ins(p, app, "release", "failed", nil, "x", nil, nil, nil, fin("failed")), "release_runs_kind_deployment")
	refused(t, "rollback with deployment", ins(p, app, "rollback_command", "failed", dep, "x", nil, nil, nil, fin("failed")), "release_runs_kind_deployment")
	refused(t, "deployment of another app", ins(p, app, "release", "failed", otherDep, "x", nil, nil, nil, fin("failed")), "")
	refused(t, "app of another project", ins(q, app, "release", "failed", dep, "x", nil, nil, nil, fin("failed")), "")
	refused(t, "release without command", ins(p, app, "release", "failed", dep, nil, nil, nil, nil, fin("failed")), "release_runs_kind_command")
	refused(t, "restore with command", ins(p, app, "restore", "failed", nil, "x", nil, nil, nil, fin("failed")), "release_runs_kind_command")
	refused(t, "command with newline", ins(p, app, "release", "failed", dep, "a\nb", nil, nil, nil, fin("failed")), "")
	refused(t, "command 1025", ins(p, app, "release", "failed", dep, strings.Repeat("a", 1025), nil, nil, nil, fin("failed")), "")
	refused(t, "bad kind", ins(p, app, "weird", "failed", nil, "x", nil, nil, nil, fin("failed")), "")
	refused(t, "bad status", ins(p, app, "release", "weird", dep, "x", nil, nil, nil, fin("failed")), "")
	refused(t, "logs on rollback", ins(p, app, "rollback_command", "failed", nil, "x", nil, 1, 2, fin("failed")), "release_runs_kind_logs")
	refused(t, "log range reversed", ins(p, app, "release", "failed", dep, "x", nil, 5, 2, fin("failed")), "release_runs_log_range")
	refused(t, "log to without from", ins(p, app, "release", "failed", dep, "x", nil, nil, 2, fin("failed")), "release_runs_log_range")
	refused(t, "running but finished", ins(p, app, "release", "running", dep, "x", nil, 0, nil, "2026-01-01T00:00:00Z"), "release_runs_finished")
	refused(t, "done but not finished", ins(p, app, "release", "failed", dep, "x", nil, nil, nil, nil), "release_runs_finished")
	refused(t, "exit code 256", f.exec(`INSERT INTO release_runs (app_id, project_id, kind, status, deployment_id, command, exit_code, finished_at) VALUES ($1, $2, 'release', 'failed', $3, 'x', 256, now())`, app, p, dep), "")
	refused(t, "error code with output", f.exec(`INSERT INTO release_runs (app_id, project_id, kind, status, deployment_id, command, error_code, finished_at) VALUES ($1, $2, 'release', 'failed', $3, 'x', 'it said: boom', now())`, app, p, dep), "")
	refused(t, "short sha", f.exec(`INSERT INTO release_runs (app_id, project_id, kind, status, deployment_id, command, commit_sha, finished_at) VALUES ($1, $2, 'release', 'failed', $3, 'x', 'abc', now())`, app, p, dep), "")

	// One queued or running action per app, but a release is not an action.
	refused(t, "second queued action", f.exec(`INSERT INTO release_runs (app_id, project_id, kind, command) VALUES ($1, $2, 'rollback_command', 'y')`, app, p), "release_runs_one_action")
	refused(t, "queued restore beside queued rollback", f.exec(`INSERT INTO release_runs (app_id, project_id, kind) VALUES ($1, $2, 'restore')`, app, p), "release_runs_one_action")
	f.must(`INSERT INTO release_runs (app_id, project_id, kind) VALUES ($1, $2, 'restore')`, other, q)
	f.must(`UPDATE release_runs SET status = 'failed', finished_at = now() WHERE app_id = $1 AND kind = 'rollback_command'`, app)
	f.must(`INSERT INTO release_runs (app_id, project_id, kind) VALUES ($1, $2, 'restore')`, app, p)

	// Log lines go with the run.
	run := f.one(`SELECT id FROM release_runs WHERE app_id = $1 AND kind = 'restore'`, app)
	f.must(`INSERT INTO release_log_lines (run_id, seq, ts, line) VALUES ($1, 0, now(), 'hi')`, run)
	refused(t, "duplicate seq", f.exec(`INSERT INTO release_log_lines (run_id, seq, ts, line) VALUES ($1, 0, now(), 'hi')`, run), "")
	refused(t, "unknown run", f.exec(`INSERT INTO release_log_lines (run_id, seq, ts, line) VALUES ($1, 0, now(), 'hi')`, uuid.New()), "")
	f.must(`DELETE FROM release_runs WHERE id = $1`, run)
	if testdb.Count(t, f.pool, `SELECT 1 FROM release_log_lines`) != 0 {
		t.Fatal("log lines outlived the run")
	}
	// Deleting the deployment deletes its release runs; deleting the app everything.
	f.must(`DELETE FROM deployments WHERE id = $1`, dep)
	if testdb.Count(t, f.pool, `SELECT 1 FROM release_runs WHERE kind = 'release' AND app_id = $1`, app) != 0 {
		t.Fatal("release runs outlived the deployment")
	}
}

func TestMigration20Snapshots(t *testing.T) {
	f := newFix17(t)
	p, q := f.project(), f.project()
	app := f.app(p, "web")
	other := f.app(q, "other")
	db := f.dbID(p, "main")
	otherDB := f.dbID(q, "main")

	ins := func(proj, a, d uuid.UUID, kind, status string, bytes, plain, sha, key, major, file, pruned any) error {
		return f.exec(insSnap, d, a, proj, nil, kind, status, bytes, plain, sha, key, major, file, pruned)
	}
	f.must(`INSERT INTO release_snapshots (database_id, app_id, project_id, kind) VALUES ($1, $2, $3, 'pre_release')`, db, app, p) // writing
	for _, st := range []string{"failed", "skipped_too_large"} {
		if err := ins(p, app, db, "pre_release", st, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatal(st, err)
		}
	}
	if err := ins(p, app, db, "pre_release", "pruned", 1, 1, hash64, key12, 18, fileName(50), "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	refused(t, "another project's app", ins(q, app, db, "pre_release", "failed", nil, nil, nil, nil, nil, nil, nil), "")
	refused(t, "another project's database", ins(p, app, otherDB, "pre_release", "failed", nil, nil, nil, nil, nil, nil, nil), "")
	refused(t, "ready without bytes", ins(p, app, db, "pre_release", "ready", nil, 1, hash64, key12, 18, fileName(1), nil), "release_snapshots_ready")
	refused(t, "ready without plain_bytes", ins(p, app, db, "pre_release", "ready", 1, nil, hash64, key12, 18, fileName(1), nil), "release_snapshots_ready")
	refused(t, "ready without sha256", ins(p, app, db, "pre_release", "ready", 1, 1, nil, key12, 18, fileName(1), nil), "release_snapshots_ready")
	refused(t, "ready without key_id", ins(p, app, db, "pre_release", "ready", 1, 1, hash64, nil, 18, fileName(1), nil), "release_snapshots_ready")
	refused(t, "ready without pg_major", ins(p, app, db, "pre_release", "ready", 1, 1, hash64, key12, nil, fileName(1), nil), "release_snapshots_ready")
	refused(t, "ready without file", ins(p, app, db, "pre_release", "ready", 1, 1, hash64, key12, 18, nil, nil), "release_snapshots_ready")
	refused(t, "bad file name", ins(p, app, db, "pre_release", "ready", 1, 1, hash64, key12, 18, "../etc/passwd", nil), "")
	refused(t, "plain file name", ins(p, app, db, "pre_release", "ready", 1, 1, hash64, key12, 18, "0000000a-0000-4000-8000-000000000000.dump", nil), "")
	refused(t, "bad sha", ins(p, app, db, "pre_release", "ready", 1, 1, "xyz", key12, 18, fileName(1), nil), "")
	refused(t, "bad key id", ins(p, app, db, "pre_release", "ready", 1, 1, hash64, "nothex", 18, fileName(1), nil), "")
	refused(t, "negative bytes", ins(p, app, db, "pre_release", "ready", -1, 1, hash64, key12, 18, fileName(1), nil), "")
	refused(t, "bad kind", ins(p, app, db, "weird", "failed", nil, nil, nil, nil, nil, nil, nil), "")
	refused(t, "bad status", ins(p, app, db, "pre_release", "weird", nil, nil, nil, nil, nil, nil, nil), "")
	refused(t, "pruned without time", ins(p, app, db, "pre_release", "failed", nil, nil, nil, nil, nil, nil, "2026-01-01T00:00:00Z"), "release_snapshots_pruned")
	refused(t, "pruned status without time", ins(p, app, db, "pre_release", "pruned", nil, nil, nil, nil, nil, nil, nil), "release_snapshots_pruned")

	// Three ready per database and kind, a fourth is refused, another kind or database is not.
	for i := 1; i <= 3; i++ {
		if err := f.readySnap(db, app, p, "pre_release", i); err != nil {
			t.Fatal(err)
		}
	}
	refused(t, "fourth ready", f.readySnap(db, app, p, "pre_release", 4), "at most 3")
	refused(t, "same file name", f.readySnap(otherDB, other, q, "pre_release", 1), "release_snapshots_file_uk")
	f.must(`UPDATE release_snapshots SET status = 'pruned', pruned_at = now() WHERE file_name = $1`, fileName(1))
	if err := f.readySnap(db, app, p, "pre_release", 4); err != nil {
		t.Fatal("after pruning one:", err)
	}
	if err := f.readySnap(db, app, p, "pre_restore", 5); err != nil {
		t.Fatal("other kind:", err)
	}
	if err := f.readySnap(otherDB, other, q, "pre_release", 6); err != nil {
		t.Fatal("other database:", err)
	}
	// A late status flip to ready is counted too.
	f.must(`INSERT INTO release_snapshots (database_id, app_id, project_id, kind) VALUES ($1, $2, $3, 'pre_release')`, db, app, p)
	refused(t, "writing to ready beyond three",
		f.exec(`UPDATE release_snapshots SET status = 'ready', bytes = 1, plain_bytes = 1, sha256 = $1, key_id = $2, pg_major = 18, file_name = $3
		        WHERE database_id = $4 AND status = 'writing'`, hash64, key12, fileName(9), db), "at most 3")

	// Deleting the database or the app takes its snapshots; a deleted run only nulls the link.
	run := f.one(`INSERT INTO release_runs (app_id, project_id, kind) VALUES ($1, $2, 'restore') RETURNING id`, app, p)
	f.must(`UPDATE release_snapshots SET release_run_id = $1 WHERE file_name = $2`, run, fileName(2))
	f.must(`UPDATE release_runs SET snapshot_id = (SELECT id FROM release_snapshots WHERE file_name = $1) WHERE id = $2`, fileName(2), run)
	refused(t, "snapshot of another app", f.exec(`UPDATE release_runs SET snapshot_id = (SELECT id FROM release_snapshots WHERE file_name = $1) WHERE id = $2`, fileName(6), run), "")
	f.must(`DELETE FROM release_snapshots WHERE file_name = $1`, fileName(2))
	if testdb.Count(t, f.pool, `SELECT 1 FROM release_runs WHERE id = $1 AND snapshot_id IS NULL`, run) != 1 {
		t.Fatal("run lost or link kept")
	}
	f.must(`UPDATE release_runs SET status = 'failed', finished_at = now() WHERE id = $1`, run)
	f.must(`DELETE FROM release_runs WHERE id = $1`, run)
	f.must(`DELETE FROM databases WHERE id = $1`, db)
	if testdb.Count(t, f.pool, `SELECT 1 FROM release_snapshots WHERE database_id = $1`, db) != 0 {
		t.Fatal("snapshots outlived the database")
	}
	f.must(`DELETE FROM apps WHERE id = $1`, other)
	if testdb.Count(t, f.pool, `SELECT 1 FROM release_snapshots WHERE app_id = $1`, other) != 0 {
		t.Fatal("snapshots outlived the app")
	}
}

func TestMigration20ApprovalKinds(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	app := f.app(p, "web")
	other := f.app(f.project(), "other")
	db := f.dbID(p, "main")
	dep := f.deployment(app)
	if err := f.readySnap(db, app, p, "pre_release", 1); err != nil {
		t.Fatal(err)
	}
	snap := f.one(`SELECT id FROM release_snapshots WHERE app_id = $1`, app)
	const ins = `INSERT INTO change_requests (project_id, kind, app_id, release_snapshot_id, source_deployment_id, plan_hash, status) VALUES ($1, $2, $3, $4, $5, $6, $7)`

	f.must(ins, p, "release_rollback", app, nil, nil, hash64, "pending")
	f.must(ins, p, "release_restore", app, snap, nil, hash64, "pending")
	refused(t, "second pending undo", f.exec(ins, p, "release_rollback", app, nil, nil, hash64, "pending"), "change_requests_one_pending_release")
	refused(t, "second pending restore", f.exec(ins, p, "release_restore", app, snap, nil, hash64, "pending"), "change_requests_one_pending_release")
	f.must(ins, p, "release_rollback", app, nil, nil, hash64, "failed") // history is not limited
	refused(t, "restore without snapshot", f.exec(ins, p, "release_restore", other, nil, nil, hash64, "pending"), "change_requests_kind_release")
	refused(t, "undo with a snapshot", f.exec(ins, p, "release_rollback", other, snap, nil, hash64, "pending"), "")
	refused(t, "redeploy with a snapshot", f.exec(ins, p, "redeploy", app, snap, dep, hash64, "pending"), "change_requests_kind_release")
	refused(t, "undo with a deployment", f.exec(ins, p, "release_rollback", other, nil, dep, hash64, "failed"), "")
	refused(t, "snapshot of another app", f.exec(ins, p, "release_restore", other, snap, nil, hash64, "pending"), "")
	refused(t, "no app", f.exec(`INSERT INTO change_requests (project_id, kind, plan_hash) VALUES ($1, 'release_restore', $2)`, p, hash64), "")
	refused(t, "unknown kind", f.exec(ins, p, "release_weird", app, nil, nil, hash64, "failed"), "change_requests_kind_check")

	// A snapshot that goes (pruned row deleted, database deleted) fails the waiting restore.
	f.must(`DELETE FROM release_snapshots WHERE id = $1`, snap)
	var status string
	var released any
	if err := f.pool.QueryRow(t.Context(), `SELECT status, release_snapshot_id FROM change_requests WHERE kind = 'release_restore' AND app_id = $1`, app).Scan(&status, &released); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || released != nil {
		t.Fatalf("restore request after the snapshot went: %s %v", status, released)
	}
	// The undo request is untouched.
	if testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE kind = 'release_rollback' AND status = 'pending' AND app_id = $1`, app) != 1 {
		t.Fatal("undo request changed")
	}
}

// Up, down, up again, with data in every new place.
func TestMigration20UpDownUp(t *testing.T) {
	f := newFix17(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot17(t), "db", "migrations", "00020_release_command.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	p := f.project()
	src := f.source(p, 100)
	app := f.app(p, "web")
	db := f.dbID(p, "main")
	dep := f.deployment(app)
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{port,release,release_timeout,rollback}', release_command = 'x', rollback_command = 'y', release_timeout_seconds = 90 WHERE id = $2`, src, app)
	f.must(`INSERT INTO release_runs (app_id, project_id, kind, status, deployment_id, command, log_from_seq) VALUES ($1, $2, 'release', 'running', $3, 'x', 0)`, app, p, dep)
	if err := f.readySnap(db, app, p, "pre_release", 1); err != nil {
		t.Fatal(err)
	}
	snap := f.one(`SELECT id FROM release_snapshots`)
	f.must(`INSERT INTO change_requests (project_id, kind, app_id, release_snapshot_id, plan_hash) VALUES ($1, 'release_restore', $2, $3, $4)`, p, app, snap, hash64)
	f.must(`INSERT INTO change_requests (project_id, kind, app_id, source_deployment_id, plan_hash) VALUES ($1, 'redeploy', $2, $3, $4)`, p, app, dep, hash64)

	f.must(down)
	gone := func(q string) {
		t.Helper()
		if testdb.Count(t, f.pool, q) != 0 {
			t.Fatalf("still there after Down: %s", q)
		}
	}
	gone(`SELECT 1 FROM information_schema.tables WHERE table_name IN ('release_runs', 'release_log_lines', 'release_snapshots')`)
	gone(`SELECT 1 FROM information_schema.columns WHERE column_name IN ('release_command', 'release_timeout_seconds', 'rollback_command', 'release_snapshot_id')`)
	gone(`SELECT 1 FROM pg_proc WHERE proname IN ('release_snapshots_keep_three', 'change_requests_snapshot_gone')`)
	// The old rows are kept; the old CHECKs are back.
	var mf []string
	if err := f.pool.QueryRow(t.Context(), `SELECT managed_fields FROM apps WHERE id = $1`, app).Scan(&mf); err != nil || len(mf) != 1 || mf[0] != "port" {
		t.Fatalf("managed_fields after Down: %v %v", mf, err)
	}
	if testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE kind = 'redeploy'`) != 1 || testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE kind = 'release_restore'`) != 0 {
		t.Fatal("change requests after Down")
	}
	refused(t, "new field after Down", f.exec(`UPDATE apps SET managed_fields = '{release}' WHERE id = $1`, app), "apps_managed_fields_known")
	refused(t, "new kind after Down", f.exec(`INSERT INTO change_requests (project_id, kind, app_id, plan_hash) VALUES ($1, 'release_rollback', $2, $3)`, p, app, hash64), "change_requests_kind_check")

	f.must(up)
	f.must(`UPDATE apps SET managed_fields = '{release,release_timeout,rollback}', release_command = 'z' WHERE id = $1`, app)
	refused(t, "check back after Up", f.exec(`UPDATE apps SET release_command = $1 WHERE id = $2`, "a\nb", app), "apps_release_command_ok")
	f.must(`INSERT INTO change_requests (project_id, kind, app_id, plan_hash) VALUES ($1, 'release_rollback', $2, $3)`, p, app, hash64)
}
