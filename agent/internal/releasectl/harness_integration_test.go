//go:build integration

package releasectl

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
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
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/snapshot"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
)

const (
	appPassword   = "app-password-for-the-test"
	envSecret     = "s3cr3t-env-value-9f8e7d"
	registryPw    = "registry-pw-123456"
	liveImage     = "127.0.0.1:5000/proj/web:live"
	dbContainer   = "modulo-db-0a1b2c3d"
	dbSlug        = "main-pg"
	rollbackShell = "npx knex migrate:down"
)

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// envLoader is a deploy.EnvOverlayLoader with one variable that is a secret.
type envLoader struct{}

func (envLoader) LoadEnv(context.Context, uuid.UUID) (map[string]string, error) {
	return map[string]string{"API_KEY": envSecret}, nil
}
func (envLoader) LoadEnvOverlay(context.Context, uuid.UUID) (map[string]string, []string, []string, error) {
	return map[string]string{"API_KEY": envSecret, "DATABASE_URL": "postgres://app:" + appPassword + "@" + dbSlug + "/app"}, []string{appPassword}, nil, nil
}

type testApp struct {
	id        uuid.UUID
	slug      string
	container string
}

type env struct {
	t      *testing.T
	pool   *pgxpool.Pool
	d      deps.Deps
	fake   *dockerx.Fake
	svc    *Service
	snaps  *snapshot.Manager
	dir    string
	logs   *lockedBuf
	proj   uuid.UUID
	admin  uuid.UUID
	dev    uuid.UUID
	web    testApp
	worker testApp // a second app linked to the same database
	dbid   uuid.UUID
	depID  uuid.UUID

	mu sync.Mutex
	// payload is what the fake pg_dump writes; dumpExit is its exit code.
	payload  []byte
	dumpExit int
	// restoreExit is what the fake restore helper exits with; onRestore runs inside it.
	restoreExit int
	onRestore   func(ctx context.Context, call dockerx.FakeOneShot) (int, error)
	// sessions is what the fake psql reports as connected sessions.
	sessions string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	k, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuf{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	fake := &dockerx.Fake{}
	fake.Containers = map[string]*dockerx.FakeContainer{}
	fake.Images = map[string]bool{liveImage: true}
	fake.ImageUsers = map[string]string{liveImage: "1000:1000"}
	cfg := config.Config{RegistryUser: "modulo", RegistryPassword: config.NewSecret(registryPw)}
	d := deps.Deps{Pool: pool, Q: db.New(pool), Config: cfg, Log: log, Docker: fake, Secrets: secrets.NewService(k, nil, log)}
	e := &env{t: t, pool: pool, d: d, fake: fake, logs: logs, dir: filepath.Join(t.TempDir(), "snaps"), payload: randBytes(4000), sessions: "0\n"}
	e.snaps = snapshot.NewWith(d, snapshot.Config{Dir: e.dir, MaxBytes: 1 << 20, BudgetBytes: 1 << 30, Kept: 3, Deadline: time.Minute})
	e.snaps.Sem = make(chan struct{}, 1)
	e.svc = New(d)
	e.svc.Snaps, e.svc.Env = e.snaps, envLoader{}
	e.svc.ConnWait, e.svc.ConnPoll, e.svc.StartWait, e.svc.StopTimeout = 150*time.Millisecond, 10*time.Millisecond, 200*time.Millisecond, time.Second

	e.proj = testdb.Project(t, pool, "proj-"+uuid.NewString()[:8])
	e.admin = testdb.User(t, pool, false)
	e.dev = testdb.User(t, pool, false)
	testdb.Member(t, pool, e.proj, e.admin, "admin")
	testdb.Member(t, pool, e.proj, e.dev, "developer")
	testdb.Installation(t, pool, 1, 50, "acme/site")
	e.web = e.newApp("web", true)
	e.worker = e.newApp("worker", false)
	e.depID = e.liveDeployment(e.web)
	e.liveDeployment(e.worker)
	e.dbid = e.newDatabase()
	e.link(e.web.id)
	e.link(e.worker.id)
	e.exec(`UPDATE apps SET rollback_command = $2, release_timeout_seconds = 90 WHERE id = $1`, e.web.id, rollbackShell)
	fake.Containers[dbContainer] = &dockerx.FakeContainer{ID: "db", Running: true, Networks: map[string]bool{}}
	fake.OneShotStreamFunc = e.oneShot
	fake.ExecFunc = e.execFunc
	return e
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	copy(b, "PGDMP\x01\x0e\x00")
	return b
}

func (e *env) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), q, args...); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
}

func (e *env) count(q string, args ...any) int { return testdb.Count(e.t, e.pool, q, args...) }

// newApp inserts an app; the first one has the live deployment container.
func (e *env) newApp(slug string, _ bool) testApp {
	return testApp{id: testdb.App(e.t, e.pool, e.proj, slug, 50, "main"), slug: slug}
}

// liveDeployment inserts a build and a live deployment for the app, with a running container.
func (e *env) liveDeployment(a testApp) uuid.UUID {
	e.t.Helper()
	sha := (strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", ""))[:40]
	var build, dep uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO builds (app_id, trigger, status, commit_sha, image_ref) VALUES ($1, 'push', 'succeeded', $2, $3) RETURNING id`,
		a.id, sha, liveImage).Scan(&build); err != nil {
		e.t.Fatal(err)
	}
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO deployments (app_id, build_id, trigger, status, image_ref, commit_sha, live_at) VALUES ($1, $2, 'push', 'live', $3, $4, now()) RETURNING id`,
		a.id, build, liveImage, sha).Scan(&dep); err != nil {
		e.t.Fatal(err)
	}
	name := deploy.ContainerName(a.slug, dep)
	e.exec(`UPDATE deployments SET container_name = $2 WHERE id = $1`, dep, name)
	e.exec(`UPDATE apps SET current_deployment_id = $2 WHERE id = $1`, a.id, dep)
	e.fake.Containers[name] = &dockerx.FakeContainer{ID: "c-" + a.slug, Running: true, Networks: map[string]bool{}}
	if a.slug == "web" {
		e.web.container = name
	} else {
		e.worker.container = name
	}
	return dep
}

func (e *env) newDatabase() uuid.UUID {
	e.t.Helper()
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		e.t.Fatal(err)
	}
	row, err := e.d.Q.CreateDatabase(context.Background(), db.CreateDatabaseParams{
		ProjectID: e.proj, Slug: dbSlug, Kind: "postgres", Version: "18", MemoryMb: 512, CpuMillis: 1000, DiskQuotaMb: 2048, CreatedVia: "panel",
	})
	if err != nil {
		e.t.Fatal(err)
	}
	pw, keyID, _ := e.d.Secrets.SealOwn([]byte(appPassword))
	ro, _, _ := e.d.Secrets.SealOwn([]byte("ro-pw"))
	rw, _, _ := e.d.Secrets.SealOwn([]byte("rw-pw"))
	e.exec(`UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$3, sealed_rw_password=$4, key_id=$5, image_ref=$6, container_name=$7 WHERE id=$1`,
		row.ID, pw, ro, rw, keyID, img.Ref, dbContainer)
	return row.ID
}

func (e *env) link(app uuid.UUID) {
	e.exec(`INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, 'DATABASE_URL')`, e.dbid, app, e.proj)
}

// oneShot answers the fake's RunOneShotStream: the snapshot dump and the restore helper.
func (e *env) oneShot(ctx context.Context, call dockerx.FakeOneShot, w io.Writer) (int, error) {
	e.mu.Lock()
	payload, dumpExit, restoreExit, on := e.payload, e.dumpExit, e.restoreExit, e.onRestore
	e.mu.Unlock()
	switch {
	case strings.HasPrefix(call.Spec.Name, "modulo-snap-"):
		if dumpExit != 0 {
			return dumpExit, nil
		}
		_, err := w.Write(payload)
		return 0, err
	case strings.HasPrefix(call.Spec.Name, "modulo-restore-"):
		if on != nil {
			return on(ctx, call)
		}
		return restoreExit, nil
	}
	return 0, fmt.Errorf("unexpected one-shot %s", call.Spec.Name)
}

// execFunc answers the admin psql inside the database container.
func (e *env) execFunc(call dockerx.FakeExec) (int, string, error) {
	if strings.Contains(call.Stdin, "pg_stat_activity") {
		e.mu.Lock()
		defer e.mu.Unlock()
		return 0, e.sessions, nil
	}
	return 0, "", nil
}

// takeSnapshot makes a ready pre_release snapshot of the database for the web app.
func (e *env) takeSnapshot(payload []byte) uuid.UUID {
	e.t.Helper()
	e.mu.Lock()
	e.payload = payload
	e.mu.Unlock()
	r, err := e.snaps.TakeForRelease(context.Background(), uuid.Nil, e.web.id, e.dbid)
	if err != nil || !r.Ready() {
		e.t.Fatalf("snapshot: %+v %v", r, err)
	}
	time.Sleep(2 * time.Millisecond)
	return r.ID
}

// action inserts a queued run and returns it with the job that names it.
func (e *env) rollbackRun(requester uuid.UUID) (uuid.UUID, db.Job) {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by) VALUES ($1, $2, 'rollback_command', 'queued', $3, $4) RETURNING id`,
		e.web.id, e.proj, rollbackShell, requester).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id, e.job(contracts.JobReleaseRollback, id, requester)
}

func (e *env) restoreRun(snap uuid.UUID, requester uuid.UUID) (uuid.UUID, db.Job) {
	e.t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO release_runs (app_id, project_id, kind, status, requested_by, snapshot_id) VALUES ($1, $2, 'restore', 'queued', $3, $4) RETURNING id`,
		e.web.id, e.proj, requester, snap).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id, e.job(contracts.JobReleaseRestore, id, requester)
}

func (e *env) job(t contracts.JobType, run, requester uuid.UUID) db.Job {
	p, _ := json.Marshal(map[string]string{"run_id": run.String()})
	return db.Job{ID: 1, Type: string(t), Payload: p,
		ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: requester, Valid: true}}
}

type runState struct {
	status    string
	exit      *int
	code      *string
	started   *time.Time
	finished  *time.Time
	snapshot  *uuid.UUID
	logsFrom  *int
	changeReq *uuid.UUID
}

func (e *env) state(run uuid.UUID) runState {
	e.t.Helper()
	var s runState
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status, exit_code, error_code, started_at, finished_at, snapshot_id, log_from_seq, change_request_id FROM release_runs WHERE id = $1`, run).
		Scan(&s.status, &s.exit, &s.code, &s.started, &s.finished, &s.snapshot, &s.logsFrom, &s.changeReq); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (s runState) codeStr() string {
	if s.code == nil {
		return ""
	}
	return *s.code
}

// log is the run's stored log, one line per row.
func (e *env) log(run uuid.UUID) string {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT line FROM release_log_lines WHERE run_id = $1 ORDER BY seq`, run)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			e.t.Fatal(err)
		}
		b.WriteString(l + "\n")
	}
	return b.String()
}

// callIndex is the position of the first recorded call with this prefix, or -1.
func (e *env) callIndex(prefix string) int {
	for i, c := range e.fake.Calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

func (e *env) calls(prefix string) int {
	n := 0
	for _, c := range e.fake.Calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

// noSecrets fails the test when any secret appears in what a user could read.
func (e *env) noSecrets(run uuid.UUID, extra ...string) {
	e.t.Helper()
	hay := e.log(run) + "\n" + e.logs.String()
	rows, err := e.pool.Query(context.Background(), `SELECT metadata::text FROM audit_log`)
	if err != nil {
		e.t.Fatal(err)
	}
	for rows.Next() {
		var m string
		_ = rows.Scan(&m)
		hay += m
	}
	rows.Close()
	for _, s := range append([]string{envSecret, appPassword, registryPw}, extra...) {
		if strings.Contains(hay, s) {
			e.t.Fatalf("secret %q leaked into a log, audit row or agent log", s)
		}
	}
}

func (e *env) newProject() uuid.UUID {
	return testdb.Project(e.t, e.pool, "other-"+uuid.NewString()[:8])
}
