//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/releasectl"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
)

// The release step with real snapshots and the fake Docker.

type okImages struct{}

func (okImages) Check(context.Context, string) (string, error)  { return "sha256:ok", nil }
func (okImages) Digest(context.Context, string) (string, error) { return "sha256:ok", nil }

type renv struct {
	t      *testing.T
	pool   *pgxpool.Pool
	d      deps.Deps
	fake   *dockerx.Fake
	rt     *deploy.Runtime
	snaps  *snapshot.Manager
	proj   uuid.UUID
	admin  uuid.UUID
	app    uuid.UUID
	dumpOK bool
	big    bool
	seq    int
}

func newRenv(t *testing.T) *renv {
	t.Helper()
	pool, _ := testdb.New(t)
	k, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fake := &dockerx.Fake{}
	fake.Containers = map[string]*dockerx.FakeContainer{}
	cfg := config.Config{RegistryUser: "modulo", RegistryPassword: config.NewSecret("registry-pw-123"), TraefikContainer: "modulo-traefik-1", AppDomain: "platform.test", AppHostTemplate: "{app}-app.{zone}", MaxDeploys: 2, DeployGrace: time.Second}
	d := deps.Deps{Pool: pool, Q: db.New(pool), Config: cfg, Log: log, Docker: fake, Secrets: secrets.NewService(k, nil, log)}
	e := &renv{t: t, pool: pool, d: d, fake: fake, dumpOK: true}
	e.snaps = snapshot.NewWith(d, snapshot.Config{Dir: filepath.Join(t.TempDir(), "s"), MaxBytes: 1 << 20, BudgetBytes: 1 << 30, Kept: 3, Deadline: time.Minute})
	e.snaps.Sem = make(chan struct{}, 1)
	e.rt = deploy.NewRuntime(d, deploy.Ports{Docker: fake, Router: &deploy.FakeRouter{}, Images: okImages{}, StatePoll: 5 * time.Millisecond,
		PreRelease: preRelease(d.Q, e.snaps)})
	e.proj = testdb.Project(t, pool, "proj")
	e.admin = testdb.User(t, pool, false)
	testdb.Member(t, pool, e.proj, e.admin, "admin")
	testdb.Installation(t, pool, 5, 50, "acme/site")
	e.app = testdb.App(t, pool, e.proj, "web", 50, "main")
	fake.ProbeLogs = "attempt 1: tcp connect ok (1 of 2 in a row)\nattempt 2: tcp connect ok (2 of 2 in a row)"
	fake.OneShotStreamFunc = func(_ context.Context, call dockerx.FakeOneShot, w io.Writer) (int, error) {
		switch {
		case strings.HasPrefix(call.Spec.Name, "modulo-snap-"):
			if !e.dumpOK {
				return 1, nil
			}
			n := 3000
			if e.big {
				n = 2 << 20
			}
			_, err := w.Write(append([]byte("PGDMP\x01\x0e\x00"), make([]byte, n)...))
			return 0, err
		}
		return 0, nil // the release container, the restore helper
	}
	fake.ExecFunc = func(call dockerx.FakeExec) (int, string, error) {
		if strings.Contains(call.Stdin, "pg_stat_activity") {
			return 0, "0\n", nil
		}
		return 0, "", nil
	}
	return e
}

func (e *renv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *renv) count(q string, args ...any) int { return testdb.Count(e.t, e.pool, q, args...) }

// database creates a linked database. kind "postgres" gets a container the admin psql can reach.
func (e *renv) database(slug, kind string) uuid.UUID {
	e.t.Helper()
	version := "18"
	if kind == "redis" {
		version = "8"
	}
	row, err := e.d.Q.CreateDatabase(context.Background(), db.CreateDatabaseParams{ProjectID: e.proj, Slug: slug, Kind: kind, Version: version, MemoryMb: 512, CpuMillis: 1000, DiskQuotaMb: 2048, CreatedVia: "panel"})
	if err != nil {
		e.t.Fatal(err)
	}
	if kind == "postgres" {
		img, _ := dbmgr.ImageFor("postgres", "18")
		pw, keyID, _ := e.d.Secrets.SealOwn([]byte("app-pw"))
		cname := fmt.Sprintf("modulo-db-%08x", e.seq)
		e.seq++
		e.exec(`UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$2, sealed_rw_password=$2, key_id=$3, image_ref=$4, container_name=$5 WHERE id=$1`, row.ID, pw, keyID, img.Ref, cname)
		e.fake.Containers[cname] = &dockerx.FakeContainer{ID: cname, Running: true, Networks: map[string]bool{}}
	}
	e.exec(`INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, $4)`, row.ID, e.app, e.proj, "DB_"+strings.ToUpper(strings.ReplaceAll(slug, "-", "_")))
	return row.ID
}

func (e *renv) deployment(trigger, image string) uuid.UUID {
	e.t.Helper()
	sha := (strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", ""))[:40]
	var build uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO builds (app_id, trigger, status, commit_sha, image_ref) VALUES ($1, 'push', 'succeeded', $2, $3) RETURNING id`, e.app, sha, image).Scan(&build); err != nil {
		e.t.Fatal(err)
	}
	id, err := e.d.Q.InsertDeployment(context.Background(), db.InsertDeploymentParams{AppID: e.app, BuildID: build, Trigger: trigger, ImageRef: image, CommitMessage: "m"})
	if err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *renv) deploy(id uuid.UUID) string {
	e.t.Helper()
	if err := e.rt.Deploy(context.Background(), db.Job{Payload: []byte(fmt.Sprintf(`{"deployment_id":%q}`, id))}); err != nil {
		e.t.Fatal(err)
	}
	var st string
	if err := e.pool.QueryRow(context.Background(), `SELECT status FROM deployments WHERE id = $1`, id).Scan(&st); err != nil {
		e.t.Fatal(err)
	}
	return st
}

func (e *renv) deployLog(id uuid.UUID) string {
	rows, _ := e.pool.Query(context.Background(), `SELECT line FROM deployment_log_lines WHERE deployment_id = $1 ORDER BY seq`, id)
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var l string
		_ = rows.Scan(&l)
		b.WriteString(l + "\n")
	}
	return b.String()
}

func (e *renv) releaseRan() int {
	n := 0
	for _, c := range e.fake.OneShotStreamCalls {
		if strings.Contains(c.Spec.Name, "release-") {
			n++
		}
	}
	return n
}

func TestReleaseSnapshotsEveryLinkedDatabaseBeforeTheCommand(t *testing.T) {
	e := newRenv(t)
	e.exec(`UPDATE apps SET release_command = 'migrate' WHERE id = $1`, e.app)
	e.database("main-pg", "postgres")
	e.database("second-pg", "postgres")
	e.database("cache", "redis")
	id := e.deployment("push", "127.0.0.1:5000/p/web:1")
	if st := e.deploy(id); st != "live" {
		t.Fatalf("status %s\n%s", st, e.deployLog(id))
	}
	var run uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT id FROM release_runs WHERE deployment_id = $1`, id).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT 1 FROM release_snapshots WHERE release_run_id = $1 AND kind = 'pre_release' AND status = 'ready'`, run); n != 2 {
		t.Fatalf("snapshots tied to the run = %d, want 2 (Redis is skipped)", n)
	}
	log := e.deployLog(id)
	for _, want := range []string{"Snapshot of main-pg taken", "Snapshot of second-pg taken", "Snapshot of cache skipped: not a Postgres database"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
	// Both dumps ran before the release container, one after another.
	last, rel := -1, -1
	for i, c := range e.fake.Calls {
		if strings.HasPrefix(c, "RunOneShotStream modulo-snap-") {
			last = i
		}
		if strings.Contains(c, "RunOneShotStream modulo-release-") {
			rel = i
		}
	}
	if last < 0 || rel < 0 || last > rel {
		t.Fatalf("order: %v", e.fake.Calls)
	}
}

func TestFailedSnapshotBlocksTheReleaseAndKeepsTheOldVersion(t *testing.T) {
	e := newRenv(t)
	e.database("main-pg", "postgres")
	first := e.deployment("push", "127.0.0.1:5000/p/web:1")
	if st := e.deploy(first); st != "live" {
		t.Fatal(st)
	}
	e.exec(`UPDATE apps SET release_command = 'migrate' WHERE id = $1`, e.app)
	e.dumpOK = false
	second := e.deployment("push", "127.0.0.1:5000/p/web:2")
	if st := e.deploy(second); st != "failed" {
		t.Fatalf("status %s", st)
	}
	if e.releaseRan() != 0 {
		t.Fatal("the release command ran after a failed snapshot")
	}
	var st string
	var code *string
	if err := e.pool.QueryRow(context.Background(), `SELECT status, error_code FROM release_runs WHERE deployment_id = $1`, second).Scan(&st, &code); err != nil || st != "failed" || code == nil || *code != "snapshot_failed" {
		t.Fatalf("run %s %v %v", st, code, err)
	}
	var cur uuid.UUID
	_ = e.pool.QueryRow(context.Background(), `SELECT current_deployment_id FROM apps WHERE id = $1`, e.app).Scan(&cur)
	if cur != first {
		t.Fatal("the old version no longer serves")
	}
	if !strings.Contains(e.deployLog(second), "Snapshot of main-pg failed") {
		t.Fatalf("log:\n%s", e.deployLog(second))
	}
}

func TestSnapshotOverTheCapOnlyWarns(t *testing.T) {
	e := newRenv(t)
	e.exec(`UPDATE apps SET release_command = 'migrate' WHERE id = $1`, e.app)
	e.database("main-pg", "postgres")
	e.big = true
	id := e.deployment("push", "127.0.0.1:5000/p/web:1")
	if st := e.deploy(id); st != "live" {
		t.Fatalf("status %s\n%s", st, e.deployLog(id))
	}
	if e.releaseRan() != 1 || !strings.Contains(e.deployLog(id), "Warning: Snapshot of main-pg skipped") {
		t.Fatalf("log:\n%s", e.deployLog(id))
	}
}

// A rollback deploy never runs the release command or takes a snapshot, and a
// restore followed by a code rollback works together.
func TestRollbackDeployNeverReleasesAndRestoreThenRollbackWorks(t *testing.T) {
	e := newRenv(t)
	e.exec(`UPDATE apps SET release_command = 'migrate', rollback_command = 'down' WHERE id = $1`, e.app)
	dbid := e.database("main-pg", "postgres")
	d1 := e.deployment("push", "127.0.0.1:5000/p/web:1")
	if st := e.deploy(d1); st != "live" {
		t.Fatalf("status %s", st)
	}
	d2 := e.deployment("push", "127.0.0.1:5000/p/web:2")
	if st := e.deploy(d2); st != "live" {
		t.Fatalf("status %s", st)
	}
	if e.releaseRan() != 2 || e.count(`SELECT 1 FROM release_snapshots WHERE kind = 'pre_release' AND status = 'ready'`) != 2 {
		t.Fatal("setup: two releases, two snapshots expected")
	}
	// Restore the snapshot taken before release 2.
	var snap uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT s.id FROM release_snapshots s JOIN release_runs r ON r.id = s.release_run_id WHERE r.deployment_id = $1`, d2).Scan(&snap); err != nil {
		t.Fatal(err)
	}
	var run uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `INSERT INTO release_runs (app_id, project_id, kind, status, requested_by, snapshot_id) VALUES ($1, $2, 'restore', 'queued', $3, $4) RETURNING id`, e.app, e.proj, e.admin, snap).Scan(&run); err != nil {
		t.Fatal(err)
	}
	rel := releasectl.New(e.d)
	rel.Snaps, rel.Env = e.snaps, deploy.NopEnv{}
	rel.ConnWait, rel.StartWait = 100*time.Millisecond, 200*time.Millisecond
	payload, _ := json.Marshal(map[string]string{"run_id": run.String()})
	job := db.Job{ID: 9, Type: string(contracts.JobReleaseRestore), Payload: payload, ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.admin, Valid: true}}
	if err := rel.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	var st string
	_ = e.pool.QueryRow(context.Background(), `SELECT status FROM release_runs WHERE id = $1`, run).Scan(&st)
	if st != "succeeded" {
		t.Fatalf("restore %s", st)
	}
	_ = dbid
	runsBefore := e.count(`SELECT 1 FROM release_runs`)
	snapsBefore := e.count(`SELECT 1 FROM release_snapshots`)
	dumpsBefore := e.fake.CallsTo("RunOneShotStream")
	// Now the code rollback to release 1's image.
	d3 := e.deployment("rollback", "127.0.0.1:5000/p/web:1")
	if st := e.deploy(d3); st != "live" {
		t.Fatalf("rollback status %s\n%s", st, e.deployLog(d3))
	}
	if e.releaseRan() != 2 {
		t.Fatalf("the release command ran on a rollback (%d runs)", e.releaseRan())
	}
	if e.count(`SELECT 1 FROM release_runs`) != runsBefore || e.count(`SELECT 1 FROM release_snapshots`) != snapsBefore {
		t.Fatal("a rollback deploy wrote a release run or a snapshot")
	}
	if len(e.fake.CallsTo("RunOneShotStream")) != len(dumpsBefore) {
		t.Fatalf("a rollback deploy ran a one-shot: %v", e.fake.CallsTo("RunOneShotStream"))
	}
	if !strings.Contains(e.deployLog(d3), "Skipping the release command") {
		t.Fatalf("log:\n%s", e.deployLog(d3))
	}
	var cur uuid.UUID
	_ = e.pool.QueryRow(context.Background(), `SELECT current_deployment_id FROM apps WHERE id = $1`, e.app).Scan(&cur)
	if cur != d3 {
		t.Fatal("the rollback did not go live")
	}
}
