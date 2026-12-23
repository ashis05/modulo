//go:build integration

package build_test

// The cross-package flow: the real build handler, the real
// dispatcher from handlers.New (deploy, delete_app, retention), a fake Docker,
// real route files and a real Postgres.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/build"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/handlers"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	registryPassword = "hunter2-registry"
	ghToken          = "ghs_" + "tttttttttttttttttttttttttttttt"
)

type fakeGH struct {
	mu  sync.Mutex
	sha string
}

func (f *fakeGH) InstallationToken(context.Context, int64, string) (github.Token, error) {
	return github.NewToken(ghToken), nil
}
func (f *fakeGH) HeadCommit(context.Context, github.Token, string, string) (github.Commit, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return github.Commit{SHA: f.sha, Message: "commit " + f.sha[:7]}, nil
}
func (f *fakeGH) CreateStatus(context.Context, github.Token, string, string, github.Status) error {
	return nil
}

// syncBuf is a log sink safe for concurrent use.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type flow struct {
	t        *testing.T
	pool     *pgxpool.Pool
	q        *db.Queries
	docker   *dockerx.Fake
	gh       *fakeGH
	logs     *syncBuf
	routes   string
	proj     uuid.UUID
	app      uuid.UUID
	user     uuid.UUID
	keys     *secrets.Keypair
	registry *httptest.Server
	deleted  []string // manifests deleted from the registry
	regMu    sync.Mutex
	d        deps.Deps
	h        queue.Handlers
	build    queue.Handler
}

func shaN(n int) string { return fmt.Sprintf("%040x", n) }

func newFlow(t *testing.T, gate *deps.Gate) *flow {
	t.Helper()
	pool, _ := testdb.New(t)
	f := &flow{t: t, pool: pool, q: db.New(pool), docker: &dockerx.Fake{}, gh: &fakeGH{sha: shaN(1)},
		logs: &syncBuf{}, routes: t.TempDir()}
	f.docker.ProbeLogs = "attempt 1: tcp connect ok (1 of 2 in a row)\nattempt 2: tcp connect ok (2 of 2 in a row)"
	f.proj = testdb.Project(t, pool, "proj")
	testdb.Installation(t, pool, 5, 50, "acme/site")
	f.app = testdb.App(t, pool, f.proj, "web", 50, "main")
	f.user = testdb.User(t, pool, false)
	testdb.Member(t, pool, f.proj, f.user, "admin")
	if err := os.WriteFile(filepath.Join(f.routes, "panel.yml"), []byte("# panel\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	k, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f.keys = k

	f.registry = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			// The image check confirms the config blob's size with HEAD.
			w.Header().Set("Content-Length", "2048")
		case http.MethodGet:
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.ReplaceAll(r.URL.Path, "/", "_"))
			// A small image: the real check in build and deploy reads this.
			_, _ = w.Write([]byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"digest":"sha256:cfg","size":2048},"layers":[]}`))
		case http.MethodDelete:
			f.regMu.Lock()
			f.deleted = append(f.deleted, r.URL.Path)
			f.regMu.Unlock()
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(f.registry.Close)

	log := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := config.Config{
		RegistryPushHost: strings.TrimPrefix(f.registry.URL, "http://"), RegistryPullHost: "127.0.0.1:5000",
		RegistryUser: "modulo", RegistryPassword: config.NewSecret(registryPassword), PanelBaseURL: "https://modulo.test",
		WorkDir: t.TempDir(), BuildTimeout: time.Minute, DeployTimeout: time.Minute,
		TraefikRoutesDir: f.routes, TraefikContainer: "modulo-traefik-1", AppDomain: "platform.test", AppHostTemplate: "{app}-app.{zone}",
		MaxDeploys: 2, DeployGrace: 10 * time.Millisecond,
	}
	f.d = deps.Deps{Pool: pool, Q: f.q, Config: cfg, Log: log, GitHub: f.gh, Docker: f.docker,
		Secrets: secrets.NewService(k, f.q, log), Gate: gate}
	f.h = handlers.New(f.d)
	f.build = build.NewFlowHandler(f.d, func(_ context.Context, p build.SolveParams) error {
		p.Sink.Write("compiling with token " + ghToken)
		return nil
	})
	return f
}

// build runs a manual build of commit n and returns the queued deploy job.
func (f *flow) runBuild(n int) db.Job {
	f.t.Helper()
	f.gh.mu.Lock()
	f.gh.sha = shaN(n)
	f.gh.mu.Unlock()
	id := testdb.Build(f.t, f.pool, f.app)
	if err := f.build(context.Background(), db.Job{Payload: []byte(fmt.Sprintf(`{"build_id":%q}`, id))}); err != nil {
		f.t.Fatalf("build: %v", err)
	}
	return f.lastDeployJob()
}

func (f *flow) lastDeployJob() db.Job {
	f.t.Helper()
	var j db.Job
	err := f.pool.QueryRow(context.Background(),
		`SELECT id, payload FROM jobs WHERE type = 'deploy' ORDER BY id DESC LIMIT 1`).Scan(&j.ID, &j.Payload)
	if err != nil {
		f.t.Fatal(err)
	}
	return j
}

func (f *flow) deploy(j db.Job) error { return f.h["deploy"](context.Background(), j) }

func (f *flow) depID(j db.Job) uuid.UUID {
	var p struct {
		DeploymentID string `json:"deployment_id"`
	}
	if err := json.Unmarshal(j.Payload, &p); err != nil {
		f.t.Fatal(err)
	}
	return uuid.MustParse(p.DeploymentID)
}

func (f *flow) status(id uuid.UUID) string {
	f.t.Helper()
	var s string
	if err := f.pool.QueryRow(context.Background(), `SELECT status FROM deployments WHERE id = $1`, id).Scan(&s); err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *flow) current() uuid.UUID {
	f.t.Helper()
	var c uuid.NullUUID
	if err := f.pool.QueryRow(context.Background(), `SELECT current_deployment_id FROM apps WHERE id = $1`, f.app).Scan(&c); err != nil {
		f.t.Fatal(err)
	}
	return c.UUID
}

func (f *flow) routeFile() string {
	b, _ := os.ReadFile(filepath.Join(f.routes, "app-web.yml"))
	return string(b)
}

func (f *flow) container(dep uuid.UUID) *dockerx.FakeContainer {
	return f.docker.Containers["modulo-web-"+shortID(dep)]
}

func shortID(id uuid.UUID) string { return deploy.ShortID(id) }

func (f *flow) setEnv(appLevel bool, key, value string) {
	f.t.Helper()
	sealed, err := secrets.Seal(f.keys.Public(), []byte(value))
	if err != nil {
		f.t.Fatal(err)
	}
	by := uuid.NullUUID{UUID: f.user, Valid: true}
	if appLevel {
		err = f.q.UpsertAppEnvVar(context.Background(), db.UpsertAppEnvVarParams{ProjectID: f.proj,
			AppID: uuid.NullUUID{UUID: f.app, Valid: true}, Key: key, SealedValue: sealed, KeyID: f.keys.KeyID, CreatedBy: by})
	} else {
		err = f.q.UpsertEnvVar(context.Background(), db.UpsertEnvVarParams{ProjectID: f.proj,
			Key: key, SealedValue: sealed, KeyID: f.keys.KeyID, CreatedBy: by})
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

// insertDeployment mirrors the panel's promote and redeploy: a new deployment
// of an existing build's image, and its job.
func (f *flow) insertDeployment(buildID uuid.UUID, trigger string) db.Job {
	f.t.Helper()
	ctx := context.Background()
	var image string
	if err := f.pool.QueryRow(ctx, `SELECT image_ref FROM builds WHERE id = $1`, buildID).Scan(&image); err != nil {
		f.t.Fatal(err)
	}
	var dep uuid.UUID
	if err := f.pool.QueryRow(ctx,
		`INSERT INTO deployments (app_id, build_id, trigger, image_ref, requested_by) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
		f.app, buildID, trigger, image, f.user).Scan(&dep); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ('deploy', $1::jsonb, $2, $3)`,
		fmt.Sprintf(`{"deployment_id":%q}`, dep), f.proj, f.user); err != nil {
		f.t.Fatal(err)
	}
	return f.lastDeployJob()
}

func (f *flow) buildOf(dep uuid.UUID) uuid.UUID {
	var b uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT build_id FROM deployments WHERE id = $1`, dep).Scan(&b); err != nil {
		f.t.Fatal(err)
	}
	return b
}

func hasEnv(c *dockerx.FakeContainer, kv string) bool {
	for _, e := range c.Spec.Env {
		if e == kv {
			return true
		}
	}
	return false
}

func envKeyValues(c *dockerx.FakeContainer, key string) []string {
	var out []string
	for _, e := range c.Spec.Env {
		if strings.HasPrefix(e, key+"=") {
			out = append(out, e)
		}
	}
	return out
}

// TestFlowBuildDeployPromoteRedeployDelete walks one app through its life.
func TestFlowBuildDeployPromoteRedeployDelete(t *testing.T) {
	f := newFlow(t, &deps.Gate{})
	ctx := context.Background()

	// Env at both levels: the app's value must win for FOO.
	f.setEnv(false, "FOO", "secret-123")
	f.setEnv(false, "BAR", "bar-project-1")
	f.setEnv(true, "FOO", "app-456")

	// 1. Build succeeds, a deployment and job are queued, the deploy goes live.
	job1 := f.runBuild(1)
	dep1 := f.depID(job1)
	if f.status(dep1) != "queued" {
		t.Fatalf("after the build the deployment is %s, want queued", f.status(dep1))
	}
	if err := f.deploy(job1); err != nil {
		t.Fatal(err)
	}
	if f.status(dep1) != "live" || f.current() != dep1 {
		t.Fatalf("first deploy: status %s, current %s", f.status(dep1), f.current())
	}
	c1 := f.container(dep1)
	if c1 == nil || !c1.Running {
		t.Fatal("the first container is not running")
	}
	if !strings.Contains(f.routeFile(), "modulo-web-"+shortID(dep1)) {
		t.Fatalf("route file does not point at the first container:\n%s", f.routeFile())
	}
	// Env override order reaches the container spec.
	if got := envKeyValues(c1, "FOO"); len(got) != 1 || got[0] != "FOO=app-456" {
		t.Fatalf("FOO in the container = %v, want only the app-level value", got)
	}
	if !hasEnv(c1, "BAR=bar-project-1") {
		t.Fatalf("project-level BAR missing: %v", c1.Spec.Env)
	}
	for _, s := range f.docker.Specs {
		if p := dockerx.HardeningProblems(s, false); len(p) > 0 {
			t.Fatalf("%s is not hardened: %v", s.Name, p)
		}
	}
	if len(c1.Spec.Mounts) != 0 || c1.Spec.Network != "proj_"+f.proj.String() {
		t.Fatalf("mounts or network wrong: %+v", c1.Spec)
	}

	// 2. A health failure leaves the old deployment, route and container alone.
	job2 := f.runBuild(2)
	dep2 := f.depID(job2)
	f.docker.ProbeExit, f.docker.ProbeLogs = 1, "attempt 1: connection refused"
	routeBefore := f.routeFile()
	if err := f.deploy(job2); err != nil {
		t.Fatalf("a failed health check is a handled result: %v", err)
	}
	if f.status(dep2) != "failed" || f.status(dep1) != "live" || f.current() != dep1 {
		t.Fatalf("after a failed deploy: new %s, old %s, current %s", f.status(dep2), f.status(dep1), f.current())
	}
	if f.routeFile() != routeBefore || !c1.Running {
		t.Fatal("a failed deploy changed the route or stopped the old container")
	}
	if f.container(dep2) != nil {
		t.Fatal("the failed deployment's container was not removed")
	}
	f.docker.ProbeExit, f.docker.ProbeLogs = 0, "attempt 1: ok (1 of 2 in a row)\nattempt 2: ok (2 of 2 in a row)"

	// 3. Deploy build 2 for real, then Promote the first build's image back.
	dep3Job := f.insertDeployment(f.buildOf(dep2), "manual")
	dep3 := f.depID(dep3Job)
	if err := f.deploy(dep3Job); err != nil {
		t.Fatal(err)
	}
	if f.status(dep3) != "live" || f.status(dep1) != "superseded" || f.container(dep1) != nil {
		t.Fatalf("second version: %s, first %s", f.status(dep3), f.status(dep1))
	}
	// Change the app's env between, then promote (rollback) the first build.
	f.setEnv(true, "FOO", "app-789")
	promoteJob := f.insertDeployment(f.buildOf(dep1), "rollback")
	promoted := f.depID(promoteJob)
	if err := f.deploy(promoteJob); err != nil {
		t.Fatal(err)
	}
	if f.status(promoted) != "live" || f.status(dep3) != "superseded" || f.current() != promoted {
		t.Fatalf("promote: %s, previous %s, current %s", f.status(promoted), f.status(dep3), f.current())
	}
	pc := f.container(promoted)
	if pc == nil || !strings.HasSuffix(pc.Spec.Image, shaN(1)) {
		t.Fatalf("the promoted container does not run the first image: %+v", pc)
	}
	if !hasEnv(pc, "FOO=app-789") {
		t.Fatalf("promote did not pick up the current env: %v", envKeyValues(pc, "FOO"))
	}

	// 4. Redeploy: same build, new container id, current env (the app-level FOO removed).
	if _, err := f.pool.Exec(ctx, `DELETE FROM env_vars WHERE app_id = $1 AND key = 'FOO'`, f.app); err != nil {
		t.Fatal(err)
	}
	reJob := f.insertDeployment(f.buildOf(promoted), "redeploy")
	re := f.depID(reJob)
	if err := f.deploy(reJob); err != nil {
		t.Fatal(err)
	}
	rc := f.container(re)
	if rc == nil || rc.ID == pc.ID || f.status(re) != "live" {
		t.Fatalf("redeploy: container %+v (old id %s) status %s", rc, pc.ID, f.status(re))
	}
	if !hasEnv(rc, "FOO=secret-123") {
		t.Fatalf("with the app value removed the project value must apply, got %v", envKeyValues(rc, "FOO"))
	}
	if f.container(promoted) != nil {
		t.Fatal("the replaced container was not removed after the grace period")
	}
	if n := testdb.Count(t, f.pool, `SELECT 1 FROM deployments WHERE status = 'live'`); n != 1 {
		t.Fatalf("live deployments = %d", n)
	}

	// 5. Redaction grep: nothing secret in the agent's log or the stored logs.
	logText := f.logs.String()
	var stored strings.Builder
	rows, err := f.pool.Query(ctx, `SELECT line FROM deployment_log_lines UNION ALL SELECT line FROM build_log_lines`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var l string
		_ = rows.Scan(&l)
		stored.WriteString(l + "\n")
	}
	rows.Close()
	for _, bad := range []string{"secret-123", "app-456", "app-789", "bar-project-1", registryPassword, "ghs_"} {
		if strings.Contains(logText, bad) || strings.Contains(stored.String(), bad) {
			t.Fatalf("%q leaked into a log", bad)
		}
	}

	// 6. delete_app: a developer is refused, an admin cleans everything up.
	if n, err := f.q.SetAppDeleting(ctx, f.app); err != nil || n != 1 {
		t.Fatalf("mark deleting: %d %v", n, err)
	}
	dev := testdb.User(t, f.pool, false)
	testdb.Member(t, f.pool, f.proj, dev, "developer")
	payload := []byte(fmt.Sprintf(`{"app_id":%q}`, f.app))
	delJob := func(u uuid.UUID) db.Job {
		return db.Job{ID: 99, Type: "delete_app", Payload: payload,
			RequestedBy: uuid.NullUUID{UUID: u, Valid: true}, ProjectID: uuid.NullUUID{UUID: f.proj, Valid: true}}
	}
	if err := f.h["delete_app"](ctx, delJob(dev)); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("a developer must be refused, got %v", err)
	}
	if testdb.Count(t, f.pool, `SELECT 1 FROM apps`) != 1 || f.container(re) == nil {
		t.Fatal("a refused delete changed something")
	}

	if err := f.h["delete_app"](ctx, delJob(f.user)); err != nil {
		t.Fatalf("delete_app: %v", err)
	}
	for _, q := range []string{
		`SELECT 1 FROM apps`, `SELECT 1 FROM builds`, `SELECT 1 FROM deployments`,
		`SELECT 1 FROM deployment_log_lines`, `SELECT 1 FROM build_log_lines`, `SELECT 1 FROM env_vars WHERE app_id IS NOT NULL`,
	} {
		if n := testdb.Count(t, f.pool, q); n != 0 {
			t.Fatalf("%q still has %d rows", q, n)
		}
	}
	if n := testdb.Count(t, f.pool, `SELECT 1 FROM env_vars WHERE app_id IS NULL`); n != 2 {
		t.Fatalf("project-level env vars = %d, want 2 (they belong to the project)", n)
	}
	if f.routeFile() != "" {
		t.Fatal("the route file is still there")
	}
	if _, err := os.Stat(filepath.Join(f.routes, "panel.yml")); err != nil {
		t.Fatalf("panel.yml must never be touched: %v", err)
	}
	if got := f.docker.RunningNames(); len(got) != 1 || got[0] != "modulo-traefik-1" {
		t.Fatalf("containers left: %v", got)
	}
	if _, ok := f.docker.Networks["proj_"+f.proj.String()]; ok {
		t.Fatal("the project network was not removed")
	}
	if n := testdb.Count(t, f.pool, `SELECT 1 FROM projects WHERE id = $1 AND subnet_index IS NULL`, f.proj); n != 1 {
		t.Fatal("the subnet index was not freed")
	}
	if n := testdb.Count(t, f.pool, `SELECT 1 FROM audit_log WHERE action = 'app.deleted' AND target = 'web'`); n != 1 {
		t.Fatal("no audit entry")
	}
	f.regMu.Lock()
	gone := len(f.deleted)
	f.regMu.Unlock()
	if gone == 0 {
		t.Fatal("no manifests were deleted from the registry")
	}
	// A re-run finds nothing and succeeds.
	f.docker.Calls = nil
	if err := f.h["delete_app"](ctx, delJob(f.user)); err != nil || len(f.docker.Calls) != 0 {
		t.Fatalf("second delete: %v, calls %v", err, f.docker.Calls)
	}
}

// TestFlowRegistryGCGateBlocksADeploy: while registry GC holds the gate, a
// deploy does not start; it runs when GC is done.
func TestFlowRegistryGCGateBlocksADeploy(t *testing.T) {
	gate := &deps.Gate{}
	f := newFlow(t, gate)
	job := f.runBuild(1)
	dep := f.depID(job)

	release := gate.Exclusive() // registry GC is running
	done := make(chan error, 1)
	go func() { done <- f.deploy(job) }()

	select {
	case err := <-done:
		t.Fatalf("the deploy ran during registry GC (err %v)", err)
	case <-time.After(300 * time.Millisecond):
	}
	if f.status(dep) != "queued" || len(f.docker.CallsTo("PullImage")) != 0 {
		t.Fatalf("the deploy started during GC: %s", f.status(dep))
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the deploy did not run after GC finished")
	}
	if f.status(dep) != "live" {
		t.Fatalf("status after GC = %s", f.status(dep))
	}
}
