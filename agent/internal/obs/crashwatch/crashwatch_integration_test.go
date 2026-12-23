//go:build integration

package crashwatch

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/obs"
	"github.com/ashis05/modulo/agent/internal/obs/redact"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Against real Docker and a real (throwaway) database. Every container
// is named crashtest-*, has no published port and a small memory limit, and is removed
// afterwards.

const busybox = "busybox:1.37.0"

const envSecret = "Wh4t-A-S3cr3t-Value"

type realEnv struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	docker *dockerx.Client
	w      *Watcher
	logs   *logBuf
	proj   uuid.UUID
}

func newRealEnv(t *testing.T) *realEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	d, err := dockerx.New()
	if err != nil {
		t.Skip("no docker client:", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.Ping(ctx); err != nil {
		t.Skip("no docker daemon:", err)
	}
	if err := d.PullImage(ctx, busybox, dockerx.PullAuth{Password: config.NewSecret("")}); err != nil {
		t.Skip("cannot pull busybox:", err)
	}
	pool, _ := testdb.New(t)
	e := &realEnv{t: t, ctx: ctx, pool: pool, docker: d, logs: &logBuf{}}
	e.proj = testdb.Project(t, pool, "p-"+uuid.NewString()[:8])
	testdb.Installation(t, pool, 1, 1, "acme/a")
	dp := deps.Deps{Pool: pool, Q: db.New(pool), Docker: d, Config: config.Config{},
		Log: slog.New(slog.NewTextHandler(e.logs, nil))}
	e.w = New(dp)
	e.w.LoadRedactor = func(context.Context, obs.Target) (*redact.Redactor, error) {
		return redact.New([]string{envSecret}), nil
	}
	return e
}

// run starts the watcher and gives its event subscription a moment.
func (e *realEnv) run() (stop func()) {
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() { e.w.Run(ctx); close(done) }()
	time.Sleep(800 * time.Millisecond)
	return func() { cancel(); <-done }
}

// dep is a deployment on an app of its own (an app has one live deployment).
type dep struct {
	id   uuid.UUID
	name string // the container name
	slug string
	app  uuid.UUID
}

// deployment inserts an app with one deployment of the given status.
func (e *realEnv) deployment(status string) dep {
	e.t.Helper()
	slug := "web-" + uuid.NewString()[:8]
	app := testdb.App(e.t, e.pool, e.proj, slug, 1, "main")
	build := testdb.Build(e.t, e.pool, app)
	d := dep{id: uuid.New(), name: fmt.Sprintf("crashtest-web-%08x", rand.Uint32()), slug: slug, app: app}
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO deployments (id, app_id, build_id, trigger, status, image_ref, container_name, created_at, started_at, live_at)
		VALUES ($1, $2, $3, 'manual', $4, 'img', $5, now(), now(), now())`, d.id, app, build, status, d.name); err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (d dep) labels(e *realEnv) map[string]string {
	return map[string]string{contracts.LabelProject: e.proj.String(), contracts.LabelApp: d.slug, contracts.LabelDeployment: d.id.String()}
}

func (e *realEnv) database() (uuid.UUID, string) {
	e.t.Helper()
	var id uuid.UUID
	var name string
	if err := e.pool.QueryRow(e.ctx, `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb)
		VALUES ($1, $2, 'postgres', '17', 256, 500, 512) RETURNING id, container_name`, e.proj, "db-"+uuid.NewString()[:6]).Scan(&id, &name); err != nil {
		e.t.Fatal(err)
	}
	return id, name
}

type spec struct {
	name, script string
	memMB        int64
	labels       map[string]string
	restart      string
	env          []string
}

func (e *realEnv) start(s spec) {
	e.t.Helper()
	labels := map[string]string{"modulo.test": "crashtest"}
	for k, v := range s.labels {
		labels[k] = v
	}
	if s.memMB == 0 {
		s.memMB = 32
	}
	e.t.Cleanup(func() { _ = e.docker.Remove(context.Background(), s.name) })
	_, err := e.docker.CreateAndStart(e.ctx, dockerx.ContainerSpec{
		Name: s.name, Image: busybox, Cmd: []string{"sh", "-c", s.script}, User: "65534:65534",
		CapDrop: []string{"ALL"}, NoNewPrivileges: true, ReadOnly: true, PidsLimit: 32, Memory: s.memMB << 20,
		NanoCPUs: 200_000_000, Env: s.env, Labels: labels, RestartPolicy: s.restart,
		LogConfig: dockerx.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "4m", "max-file": "1"}},
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *realEnv) dbLabels(id uuid.UUID) map[string]string {
	return map[string]string{contracts.LabelProject: e.proj.String(), contracts.LabelDatabase: id.String(), contracts.LabelKind: contracts.KindDatabase}
}

type row struct {
	Kind          string
	ExitCode      *int32
	OomKilled     bool
	RestartCount  int32
	AppID, DbID   *uuid.UUID
	DeploymentID  *uuid.UUID
	LastLines     *string
	ContainerName string
}

func (e *realEnv) rows(where string, args ...any) []row {
	e.t.Helper()
	rs, err := e.pool.Query(e.ctx, `SELECT kind, exit_code, oom_killed, restart_count, app_id, database_id, deployment_id, last_lines, container_name
		FROM app_runtime_events WHERE `+where+` ORDER BY id`, args...)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rs.Close()
	var out []row
	for rs.Next() {
		var r row
		if err := rs.Scan(&r.Kind, &r.ExitCode, &r.OomKilled, &r.RestartCount, &r.AppID, &r.DbID, &r.DeploymentID, &r.LastLines, &r.ContainerName); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (e *realEnv) waitRows(name string, n int) []row {
	e.t.Helper()
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if rs := e.rows("container_name = $1", name); len(rs) >= n {
			return rs
		}
	}
	e.t.Fatalf("no %d row(s) for %s: %v", n, name, e.rows("container_name = $1", name))
	return nil
}

// waitLines waits for the row's last lines: they are attached AFTER the row.
func (e *realEnv) waitLines(name string) []row {
	e.t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if rs := e.rows("container_name = $1", name); len(rs) >= 1 && rs[0].LastLines != nil {
			return rs
		}
	}
	return e.rows("container_name = $1", name)
}

// settle waits until the watcher has had the time to process earlier events:
// it crashes a canary app container and waits for its row (events are handled in order).
func (e *realEnv) settle() {
	e.t.Helper()
	d := e.deployment("live")
	e.start(spec{name: d.name, script: "exit 99", labels: d.labels(e)})
	e.waitRows(d.name, 1)
}

func TestARealCrashGivesOneExitRowWithRedactedLastLines(t *testing.T) {
	e := newRealEnv(t)
	stop := e.run()
	defer stop()
	d := e.deployment("live")
	name, dep := d.name, d.id
	e.start(spec{name: name, script: `echo "starting up"; echo "db password is $S" >&2; exit 3`, labels: d.labels(e), env: []string{"S=" + envSecret}})
	rs := e.waitRows(name, 1)
	time.Sleep(1500 * time.Millisecond) // a second row would show up by now
	rs = e.rows("container_name = $1", name)
	if len(rs) != 1 {
		t.Fatalf("rows %+v", rs)
	}
	r := rs[0]
	if r.Kind != "exit" || r.ExitCode == nil || *r.ExitCode != 3 || r.AppID == nil || *r.AppID != d.app || r.DbID != nil || r.DeploymentID == nil || *r.DeploymentID != dep {
		t.Fatalf("%+v", r)
	}
	if r.LastLines == nil || !strings.Contains(*r.LastLines, "starting up") || strings.Contains(*r.LastLines, envSecret) || !strings.Contains(*r.LastLines, redact.Marker) || len(*r.LastLines) > 4096 {
		t.Fatalf("last lines %v", r.LastLines)
	}
	if strings.Contains(e.logs.String(), envSecret) || strings.Contains(e.logs.String(), "starting up") {
		t.Fatal("log text reached the agent's log")
	}
}

// Docker stores a line over 16 KB as several parts. A secret across the 16384
// boundary must still be hidden in the crash's last lines.
func TestCrashLastLinesHideASecretAcrossDockersSixteenKBParts(t *testing.T) {
	e := newRealEnv(t)
	secret := "Ac0ss-The-16KB-Boundary-S3cret"
	e.w.LoadRedactor = func(context.Context, obs.Target) (*redact.Redactor, error) { return redact.New([]string{secret}), nil }
	stop := e.run()
	defer stop()
	d := e.deployment("live")
	// The line is built by the script, not passed in the env: an env value over the
	// agent's cap (32 KiB) now correctly gives facts without lines.
	e.start(spec{name: d.name, script: `printf '%s\n' "$(head -c 16374 /dev/zero | tr '\0' a)$S$(head -c 20000 /dev/zero | tr '\0' b)"; exit 2`, labels: d.labels(e), env: []string{"S=" + secret}})
	e.waitRows(d.name, 1)
	rs := e.waitLines(d.name)
	if rs[0].LastLines == nil || strings.Contains(*rs[0].LastLines, "Ac0ss") || strings.Contains(*rs[0].LastLines, "S3cret") || len(*rs[0].LastLines) > 4096 {
		t.Fatalf("last lines %v", rs[0].LastLines != nil)
	}
	if !strings.HasPrefix(*rs[0].LastLines, "aaaa") {
		t.Fatal("expected the start of the long line")
	}
}

func TestARealOOMGivesAnOOMRowForAnAppAndForADatabase(t *testing.T) {
	e := newRealEnv(t)
	stop := e.run()
	defer stop()
	d := e.deployment("live")
	name := d.name
	e.start(spec{name: name, script: `sh -c 'a=x; while :; do a="$a$a"; done'; sleep 1; exit 137`, memMB: 16, labels: d.labels(e)})
	rs := e.waitRows(name, 1)
	if rs[0].Kind != "oom" || !rs[0].OomKilled || rs[0].ExitCode == nil || *rs[0].ExitCode != 137 {
		t.Fatalf("%+v", rs[0])
	}
	dbID, dbName := e.database()
	e.start(spec{name: dbName, script: `sh -c 'a=x; while :; do a="$a$a"; done'; sleep 1; exit 137`, memMB: 16, labels: e.dbLabels(dbID)})
	rs = e.waitRows(dbName, 1)
	if rs[0].Kind != "oom" || rs[0].DbID == nil || *rs[0].DbID != dbID || rs[0].AppID != nil || rs[0].DeploymentID != nil {
		t.Fatalf("%+v", rs[0])
	}
}

func TestACrashLoopCollapsesToOneRestartLoopRow(t *testing.T) {
	e := newRealEnv(t)
	stop := e.run()
	defer stop()
	d := e.deployment("live")
	name := d.name
	e.start(spec{name: name, script: `echo crash; exit 1`, labels: d.labels(e), restart: "unless-stopped"})
	// Docker restarts after 0.1 s, 0.2 s, 0.4 s, ...: the fifth crash is about 3 s in.
	var rs []row
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		rs = e.rows("container_name = $1 AND kind = 'restart_loop'", name)
		if len(rs) > 0 {
			break
		}
	}
	if len(rs) != 1 {
		t.Fatalf("restart_loop rows: %d", len(rs))
	}
	time.Sleep(6 * time.Second) // the loop goes on; no new row
	all := e.rows("container_name = $1", name)
	loops := 0
	for _, r := range all {
		if r.Kind == "restart_loop" {
			loops++
		}
	}
	if loops != 1 || len(all) > 2 {
		var kinds []string
		for _, r := range all {
			kinds = append(kinds, r.Kind)
		}
		t.Fatalf("rows %v: the loop must give 1 restart_loop row and at most 1 exit row", kinds)
	}
}

func TestDeliberateStopsAndSupersededDeploymentsGiveNoRow(t *testing.T) {
	e := newRealEnv(t)
	stop := e.run()
	defer stop()

	// docker stop of a live app.
	live := e.deployment("live")
	stopped := live.name
	e.start(spec{name: stopped, script: `trap 'exit 0' TERM; while true; do sleep 1; done`, labels: live.labels(e)})
	time.Sleep(700 * time.Millisecond)
	if err := e.docker.Stop(e.ctx, stopped, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	// A deploy supersedes the old deployment, then the old container exits on its own later.
	sup := e.deployment("superseded")
	old := sup.name
	e.start(spec{name: old, script: `sleep 2; exit 1`, labels: sup.labels(e)})
	// A database restart: stop and start the same container.
	dbID, dbName := e.database()
	e.start(spec{name: dbName, script: `trap 'exit 0' TERM; while true; do sleep 1; done`, labels: e.dbLabels(dbID)})
	time.Sleep(700 * time.Millisecond)
	if err := e.docker.StopContainer(e.ctx, dbName); err != nil {
		t.Fatal(err)
	}
	if err := e.docker.StartContainer(e.ctx, dbName); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // the old container's exit has happened
	e.settle()
	for _, n := range []string{stopped, old, dbName} {
		if rs := e.rows("container_name = $1", n); len(rs) != 0 {
			t.Fatalf("%s: %+v", n, rs)
		}
	}
}

func TestAForgedLabelGivesNoRow(t *testing.T) {
	e := newRealEnv(t)
	stop := e.run()
	defer stop()
	d := e.deployment("live")
	// The labels are the real app's, but the container is not the deployment's container.
	name := fmt.Sprintf("crashtest-forged-%08x", rand.Uint32())
	e.start(spec{name: name, script: `exit 1`, labels: d.labels(e)})
	// Labels of another project.
	other := fmt.Sprintf("crashtest-other-%08x", rand.Uint32())
	l := d.labels(e)
	l[contracts.LabelProject] = uuid.NewString()
	e.start(spec{name: other, script: `exit 1`, labels: l})
	e.settle()
	for _, n := range []string{name, other} {
		if rs := e.rows("container_name = $1", n); len(rs) != 0 {
			t.Fatalf("%s: %+v", n, rs)
		}
	}
}

func TestStoppingTheAgentThenCrashingGivesOneMissedRowAndCatchUpDoesNotRepeat(t *testing.T) {
	e := newRealEnv(t)
	// No watcher is running. The app crashes and Docker restarts it, twice.
	d := e.deployment("live")
	name := d.name
	e.start(spec{name: name, script: `sleep 1; exit 3`, labels: d.labels(e), restart: "unless-stopped"})
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(300 * time.Millisecond) {
		if ri, _ := e.docker.InspectRestart(e.ctx, name); ri.RestartCount >= 2 {
			break
		}
	}
	// The agent starts: the catch-up records what happened, once.
	e.w.CatchUp(e.ctx)
	e.w.CatchUp(e.ctx)
	rs := e.rows("container_name = $1", name)
	if len(rs) != 1 || rs[0].Kind != "missed" || rs[0].RestartCount < 2 {
		t.Fatalf("rows %+v", rs)
	}
	_ = e.docker.Remove(e.ctx, name)

	// A container that crashed and stayed down while the agent was away: one exit row, not one per hour.
	d2 := e.deployment("live")
	down := d2.name
	e.start(spec{name: down, script: `echo "last words"; exit 4`, labels: d2.labels(e)})
	time.Sleep(1500 * time.Millisecond)
	for i := 0; i < 3; i++ {
		e.w.CatchUp(e.ctx)
	}
	rs = e.rows("container_name = $1", down)
	if len(rs) != 1 || rs[0].Kind != "exit" || rs[0].ExitCode == nil || *rs[0].ExitCode != 4 || rs[0].LastLines == nil || !strings.Contains(*rs[0].LastLines, "last words") {
		t.Fatalf("rows %+v", rs)
	}

	// A container that is gone though the row says live: one row, no exit code.
	gone := e.deployment("live").name
	for i := 0; i < 3; i++ {
		e.w.CatchUp(e.ctx)
	}
	rs = e.rows("container_name = $1", gone)
	if len(rs) != 1 || rs[0].Kind != "exit" || rs[0].ExitCode != nil {
		t.Fatalf("rows %+v", rs)
	}
}
