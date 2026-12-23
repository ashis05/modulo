//go:build integration

package deploy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// fakeClock records sleeps and can run a hook during one.
type fakeClock struct {
	mu      sync.Mutex
	sleeps  []time.Duration
	onSleep func(d time.Duration)
}

func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	hook := c.onSleep
	c.mu.Unlock()
	if hook != nil {
		hook(d)
	}
	return ctx.Err()
}

// recNotifier records the calls it gets.
type recNotifier struct {
	mu    sync.Mutex
	calls []string
}

func (n *recNotifier) rec(s string) error {
	n.mu.Lock()
	n.calls = append(n.calls, s)
	n.mu.Unlock()
	return nil
}
func (n *recNotifier) get() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return strings.Join(n.calls, ",")
}
func (n *recNotifier) Deploying(_ context.Context, d Deployment, url string) error {
	return n.rec("Deploying")
}
func (n *recNotifier) Live(_ context.Context, d Deployment, url string) error {
	return n.rec("Live " + url)
}
func (n *recNotifier) Failed(_ context.Context, d Deployment, _, reason string) error {
	return n.rec("Failed")
}
func (n *recNotifier) Superseded(_ context.Context, d Deployment, _ string) error {
	return n.rec("Superseded")
}

type fakeEnv struct {
	vars map[string]string
	err  error
}

func (f fakeEnv) LoadEnv(context.Context, uuid.UUID) (map[string]string, error) { return f.vars, f.err }

type tenv struct {
	pool    *pgxpool.Pool
	rt      *Runtime
	docker  *dockerx.Fake
	router  *FakeRouter
	clock   *fakeClock
	notif   *recNotifier
	images  *fakeImages
	project uuid.UUID
	app     uuid.UUID
	q       *db.Queries
}

func setup(t *testing.T) *tenv {
	t.Helper()
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "proj")
	testdb.Installation(t, pool, 5, 50, "acme/site")
	app := testdb.App(t, pool, proj, "web", 50, "main")
	e := &tenv{pool: pool, docker: &dockerx.Fake{}, router: &FakeRouter{}, clock: &fakeClock{}, notif: &recNotifier{}, images: &fakeImages{},
		project: proj, app: app, q: db.New(pool)}
	e.docker.ProbeLogs = "attempt 1: tcp connect ok (1 of 2 in a row)\nattempt 2: tcp connect ok (2 of 2 in a row)"
	cfg := config.Config{
		RegistryUser: "modulo", RegistryPassword: config.NewSecret("hunter2-registry"),
		TraefikContainer: "modulo-traefik-1", AppDomain: "platform.test", AppHostTemplate: "{app}-app.{zone}", MaxDeploys: 2, DeployGrace: 30 * time.Second,
	}
	d := deps.Deps{Pool: pool, Q: e.q, Config: cfg, Log: slog.New(slog.DiscardHandler), Docker: e.docker}
	e.rt = NewRuntime(d, Ports{Docker: e.docker, Router: e.router, Notifier: e.notif, Clock: e.clock, Images: e.images, StatePoll: 5 * time.Millisecond})
	e.rt.rereadFor, e.rt.rereadPause = 100*time.Millisecond, 20*time.Millisecond // the real wait is 30 s
	return e
}

// deployment inserts a succeeded build and a queued deployment for it.
func (e *tenv) deployment(t *testing.T) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var build uuid.UUID
	sha := (strings.ReplaceAll(uuid.NewString(), "-", "") + strings.ReplaceAll(uuid.NewString(), "-", ""))[:40]
	if err := e.pool.QueryRow(ctx,
		`INSERT INTO builds (app_id, trigger, status, commit_sha, image_ref) VALUES ($1, 'push', 'succeeded', $2, $3) RETURNING id`,
		e.app, sha, "127.0.0.1:5000/proj/web:"+sha).Scan(&build); err != nil {
		t.Fatal(err)
	}
	id, err := e.q.InsertDeployment(ctx, db.InsertDeploymentParams{
		AppID: e.app, BuildID: build, Trigger: "push", ImageRef: "127.0.0.1:5000/proj/web:" + sha, CommitMessage: "msg",
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *tenv) run(id uuid.UUID) error {
	return e.rt.Deploy(context.Background(), db.Job{Payload: []byte(fmt.Sprintf(`{"deployment_id":%q}`, id))})
}

func (e *tenv) status(t *testing.T, id uuid.UUID) (status, errMsg string) {
	t.Helper()
	var s, er *string
	if err := e.pool.QueryRow(context.Background(), `SELECT status, error FROM deployments WHERE id = $1`, id).Scan(&s, &er); err != nil {
		t.Fatal(err)
	}
	if er == nil {
		return *s, ""
	}
	return *s, *er
}

func (e *tenv) logLines(t *testing.T, id uuid.UUID) string {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT seq, line FROM deployment_log_lines WHERE deployment_id = $1 ORDER BY seq`, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for i := 0; rows.Next(); i++ {
		var seq int
		var l string
		if err := rows.Scan(&seq, &l); err != nil {
			t.Fatal(err)
		}
		if seq != i {
			t.Fatalf("log seq %d at position %d", seq, i)
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

func (e *tenv) current(t *testing.T) string {
	t.Helper()
	var c *uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT current_deployment_id FROM apps WHERE id = $1`, e.app).Scan(&c); err != nil {
		t.Fatal(err)
	}
	if c == nil {
		return ""
	}
	return c.String()
}

func probes(f *dockerx.Fake) []dockerx.ContainerSpec {
	var out []dockerx.ContainerSpec
	for _, s := range f.Specs {
		if s.Labels["modulo.probe"] == "1" {
			out = append(out, s)
		}
	}
	return out
}

func TestHappyPathThenNoDowntimeReplacement(t *testing.T) {
	e := setup(t)
	e.docker.ImageUsers = map[string]string{} // images run as root: must become 1000:1000
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	if st, msg := e.status(t, first); st != "live" || msg != "" {
		t.Fatalf("first = %s %q", st, msg)
	}
	c1 := ContainerName("web", first)
	if got := e.router.Routes["web"]; got.ContainerName != c1 || got.Port != 8080 {
		t.Fatalf("route = %+v", got)
	}
	if e.current(t) != first.String() {
		t.Fatalf("current deployment = %s", e.current(t))
	}
	// Network made, Traefik connected, pull with auth, one probe.
	net := "proj_" + e.project.String()
	if len(e.docker.CallsTo("EnsureNetwork")) != 1 || e.docker.Networks[net].SubnetIndex != 1 {
		t.Fatalf("network = %+v", e.docker.Networks)
	}
	if !e.docker.Containers["modulo-traefik-1"].Networks[net] {
		t.Fatal("traefik is not on the project network")
	}
	if n := len(probes(e.docker)); n != 1 {
		t.Fatalf("probes = %d, want exactly 1", n)
	}
	for _, s := range e.docker.Specs {
		if p := dockerx.HardeningProblems(s, false); len(p) > 0 {
			t.Fatalf("%s is not hardened: %v", s.Name, p)
		}
	}
	if app := e.docker.Containers[c1].Spec; app.User != "1000:1000" || !app.ReadOnly {
		t.Fatalf("app spec = %+v", app)
	}
	if e.notif.get() != "Deploying,Live https://web-app.platform.test" {
		t.Fatalf("notifier = %s", e.notif.get())
	}
	log := e.logLines(t, first)
	if !strings.Contains(log, "Healthy") || !strings.Contains(log, "Live at https://web-app.platform.test") {
		t.Fatalf("log:\n%s", log)
	}
	if strings.Contains(log, "hunter2-registry") {
		t.Fatal("registry password leaked")
	}

	// Second deployment: the old container is stopped only after the grace period.
	second := e.deployment(t)
	c2 := ContainerName("web", second)
	var oldRunningAtGrace, routeAtGrace string
	e.clock.onSleep = func(d time.Duration) {
		if d == 30*time.Second {
			oldRunningAtGrace = fmt.Sprint(e.docker.Containers[c1] != nil && e.docker.Containers[c1].Running)
			routeAtGrace = e.router.Routes["web"].ContainerName
		}
	}
	if err := e.run(second); err != nil {
		t.Fatal(err)
	}
	if oldRunningAtGrace != "true" || routeAtGrace != c2 {
		t.Fatalf("at grace: old running=%s route=%s (want old still running, route on the new one)", oldRunningAtGrace, routeAtGrace)
	}
	if got := e.clock.sleeps; len(got) != 3 || got[0] != 2*time.Second || got[1] != 2*time.Second || got[2] != 30*time.Second {
		t.Fatalf("sleeps = %v", got)
	}
	if _, ok := e.docker.Containers[c1]; ok {
		t.Fatal("old container was not removed after the grace period")
	}
	if !e.docker.Containers[c2].Running || e.router.Routes["web"].ContainerName != c2 {
		t.Fatal("the new version is not serving")
	}
	if st, _ := e.status(t, first); st != "superseded" {
		t.Fatalf("first = %s, want superseded", st)
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM deployments WHERE status = 'live'`); n != 1 {
		t.Fatalf("live deployments = %d, want exactly 1", n)
	}
	if e.current(t) != second.String() {
		t.Fatal("current deployment not moved")
	}
	if !strings.Contains(e.notif.get(), "Superseded") {
		t.Fatalf("notifier = %s", e.notif.get())
	}
	// The write-then-stop order: the route write comes before the old container's stop.
	calls := strings.Join(e.docker.Calls, "\n")
	if strings.Index(calls, "Stop "+c1) < strings.Index(calls, "CreateAndStart "+c2) {
		t.Fatal("old container stopped before the new one started")
	}
}

func TestFailedProbeLeavesTheRouteAndOldContainerAlone(t *testing.T) {
	e := setup(t)
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	c1 := ContainerName("web", first)
	writes := len(e.router.Calls)

	e.docker.ProbeExit, e.docker.ProbeLogs = 1, "attempt 1: tcp connect failed (0 of 2 in a row)\ngave up after 60s"
	second := e.deployment(t)
	if err := e.run(second); err != nil {
		t.Fatalf("a failed health check is a handled result, got %v", err)
	}
	st, msg := e.status(t, second)
	if st != "failed" || !strings.Contains(msg, "did not pass the health check within 60 seconds") {
		t.Fatalf("second = %s %q", st, msg)
	}
	if len(e.router.Calls) != writes || e.router.Routes["web"].ContainerName != c1 {
		t.Fatalf("route changed after a failed health check: %v", e.router.Calls[writes:])
	}
	if !e.docker.Containers[c1].Running {
		t.Fatal("the old container stopped")
	}
	if _, ok := e.docker.Containers[ContainerName("web", second)]; ok {
		t.Fatal("the failed container was not removed")
	}
	if st, _ := e.status(t, first); st != "live" || e.current(t) != first.String() {
		t.Fatal("the old deployment must stay live")
	}
	if n := len(probes(e.docker)); n != 2 { // one per deploy
		t.Fatalf("probes = %d, want one per deploy (2)", n)
	}
	if !strings.HasSuffix(e.notif.get(), "Failed") {
		t.Fatalf("notifier = %s", e.notif.get())
	}
	if log := e.logLines(t, second); !strings.Contains(log, "The previous version is still serving.") {
		t.Fatalf("log:\n%s", log)
	}
}

// blockingTail is a Docker whose app logs can be asked for.
type tailDocker struct {
	*dockerx.Fake
	tail string
}

func (d tailDocker) Logs(context.Context, string, int) (string, error) { return d.tail, nil }

func TestAppExitStopsTheProbeAtOnce(t *testing.T) {
	e := setup(t)
	td := tailDocker{Fake: e.docker, tail: "starting\nError: EROFS: Read-only file system, open '.next/cache'\nghs_" + strings.Repeat("a", 30)}
	e.rt.p.Docker = td
	id := e.deployment(t)
	name := ContainerName("web", id)
	e.docker.NextState = map[string]dockerx.ContainerState{name: {Exists: true, Running: false, ExitCode: 1, Status: "exited"}}
	e.docker.ProbeFunc = func(spec dockerx.ContainerSpec) (int, string, error) {
		time.Sleep(3 * time.Second) // a probe that would run for ages
		return 0, "", nil
	}
	start := time.Now()
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("the failure took %s: the probe was not cut short", time.Since(start))
	}
	st, msg := e.status(t, id)
	if st != "failed" || !strings.Contains(msg, "exit code 1") || !strings.Contains(msg, "read-only filesystem") {
		t.Fatalf("status = %s %q", st, msg)
	}
	log := e.logLines(t, id)
	if !strings.Contains(log, "App output (last 20 lines)") || !strings.Contains(log, "Read-only file system") {
		t.Fatalf("log:\n%s", log)
	}
	if strings.Contains(log, "ghs_") {
		t.Fatalf("a token in the app's output leaked into the deploy log:\n%s", log)
	}
	if len(e.router.Calls) != 0 {
		t.Fatal("no route may be written for a failed deployment")
	}
}

func TestRetryAfterACrashBetweenStartAndCutover(t *testing.T) {
	e := setup(t)
	id := e.deployment(t)
	name := ContainerName("web", id)
	e.router.Err = errors.New("disk full")
	if err := e.run(id); err == nil {
		t.Fatal("a route write failure must be returned so the job retries")
	}
	if _, ok := e.docker.Containers[name]; ok {
		t.Fatal("the half-deployed container must be removed")
	}
	if st, _ := e.status(t, id); st != "deploying" {
		t.Fatalf("status = %s: the queue resets it on retry", st)
	}
	// The queue's retry puts the row back and clears the log; the handler does the same itself.
	e.router.Err = nil
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.status(t, id); st != "live" {
		t.Fatalf("status = %s", st)
	}
	if n := len(e.docker.CallsTo("CreateAndStart " + name)); n != 2 {
		t.Fatalf("CreateAndStart calls = %d", n)
	}
	e.logLines(t, id) // checks the seq numbering restarted from 0
	// A job that comes round again after it finished does nothing.
	before := len(e.docker.Calls)
	if err := e.run(id); err != nil || len(e.docker.Calls) != before {
		t.Fatalf("re-running a live deployment must be a no-op (err %v)", err)
	}
}

func TestCutoverFailureRestoresTheOldRoute(t *testing.T) {
	e := setup(t)
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	c1 := ContainerName("web", first)
	second := e.deployment(t)
	// Break the database step after the route moved: the unique-live index
	// makes the transaction fail if the supersede step is skipped.
	e.clock.onSleep = func(d time.Duration) {
		if d == ReloadWait {
			_, _ = e.pool.Exec(context.Background(), `ALTER TABLE deployments RENAME TO deployments_x`)
		}
	}
	err := e.run(second)
	_, _ = e.pool.Exec(context.Background(), `ALTER TABLE IF EXISTS deployments_x RENAME TO deployments`)
	if err == nil {
		t.Fatal("expected the database failure to be returned")
	}
	if e.router.Routes["web"].ContainerName != c1 {
		t.Fatalf("route = %+v, want the old container's route restored", e.router.Routes["web"])
	}
	if _, ok := e.docker.Containers[ContainerName("web", second)]; ok {
		t.Fatal("the new container must be removed")
	}
	if !e.docker.Containers[c1].Running {
		t.Fatal("the old container must keep running")
	}
}

func TestOlderQueuedDeploymentIsCancelled(t *testing.T) {
	e := setup(t)
	older, newer := e.deployment(t), e.deployment(t)
	if err := e.run(older); err != nil {
		t.Fatal(err)
	}
	if st, msg := e.status(t, older); st != "cancelled" || !strings.Contains(msg, "newer deployment") {
		t.Fatalf("older = %s %q", st, msg)
	}
	if len(e.docker.CallsTo("CreateAndStart")) != 0 {
		t.Fatal("a cancelled deployment must not start anything")
	}
	if err := e.run(newer); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.status(t, newer); st != "live" {
		t.Fatalf("newer = %s", st)
	}
}

func TestTwoDeploymentsOfOneAppAreSerialised(t *testing.T) {
	e := setup(t)
	a := e.deployment(t)
	var mu sync.Mutex
	var order []string
	entered := make(chan struct{})
	release := make(chan struct{})
	inFlight, maxInFlight := 0, 0
	e.docker.ProbeFunc = func(spec dockerx.ContainerSpec) (int, string, error) {
		mu.Lock()
		inFlight++
		maxInFlight = max(maxInFlight, inFlight)
		order = append(order, "probe "+spec.Labels["modulo.deployment"][:8])
		first := len(order) == 1
		mu.Unlock()
		if first {
			close(entered)
			<-release
		}
		mu.Lock()
		inFlight--
		mu.Unlock()
		return 0, "", nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(1)
	go func() { defer wg.Done(); errs <- e.run(a) }()
	<-entered // A is inside its health check
	b := e.deployment(t)
	wg.Add(1)
	go func() { defer wg.Done(); errs <- e.run(b) }()
	time.Sleep(200 * time.Millisecond) // B must be waiting for A's lock now
	mu.Lock()
	if len(order) != 1 {
		mu.Unlock()
		t.Fatalf("B started its health check while A was still deploying: %v", order)
	}
	mu.Unlock()
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if maxInFlight != 1 {
		t.Fatalf("probes overlapped (%d at once)", maxInFlight)
	}
	if st, _ := e.status(t, a); st != "superseded" {
		t.Fatalf("A = %s", st)
	}
	if st, _ := e.status(t, b); st != "live" {
		t.Fatalf("B = %s", st)
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM deployments WHERE status = 'live'`); n != 1 {
		t.Fatalf("live = %d", n)
	}
}

func TestDeletingAppCancelsTheDeployment(t *testing.T) {
	e := setup(t)
	id := e.deployment(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET status = 'deleting'`); err != nil {
		t.Fatal(err)
	}
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.status(t, id); st != "cancelled" || len(e.docker.Calls) != 0 {
		t.Fatalf("status = %s, docker calls = %v", st, e.docker.Calls)
	}
}

func TestHandledFailuresBeforeTheContainerStarts(t *testing.T) {
	t.Run("image gone from the registry", func(t *testing.T) {
		e := setup(t)
		e.docker.Fail = map[string]error{"PullImage": errors.New("manifest unknown")}
		id := e.deployment(t)
		if err := e.run(id); err != nil {
			t.Fatal(err)
		}
		if st, msg := e.status(t, id); st != "failed" || !strings.Contains(msg, "no longer in the registry") {
			t.Fatalf("%s %q", st, msg)
		}
	})
	t.Run("registry or daemon down is retried", func(t *testing.T) {
		e := setup(t)
		e.docker.Fail = map[string]error{"PullImage": errors.New("connection refused")}
		id := e.deployment(t)
		if err := e.run(id); err == nil {
			t.Fatal("an infrastructure error must be returned")
		}
		if st, _ := e.status(t, id); st == "failed" {
			t.Fatal("must not be failed: the job retries")
		}
	})
	t.Run("env value that cannot be opened", func(t *testing.T) {
		e := setup(t)
		e.rt.p.Env = fakeEnv{err: &EnvValueError{Key: "DATABASE_URL"}}
		id := e.deployment(t)
		if err := e.run(id); err != nil {
			t.Fatal(err)
		}
		st, msg := e.status(t, id)
		if st != "failed" || msg != "Could not open the value of DATABASE_URL. Set it again." {
			t.Fatalf("%s %q", st, msg)
		}
		if len(e.docker.CallsTo("CreateAndStart")) != 0 {
			t.Fatal("must not start a container without its env")
		}
	})
	t.Run("env values never reach the log", func(t *testing.T) {
		e := setup(t)
		e.rt.p.Env = fakeEnv{vars: map[string]string{"TOKEN": "s3cr3t-value-123"}}
		e.docker.ProbeExit, e.docker.ProbeLogs = 1, "app said s3cr3t-value-123"
		id := e.deployment(t)
		if err := e.run(id); err != nil {
			t.Fatal(err)
		}
		if log := e.logLines(t, id); strings.Contains(log, "s3cr3t-value-123") {
			t.Fatalf("env value leaked:\n%s", log)
		}
		app := e.docker.Containers[ContainerName("web", id)]
		_ = app // removed after the failed health check; the spec is in Specs
		found := false
		for _, s := range e.docker.Specs {
			for _, kv := range s.Env {
				if kv == "TOKEN=s3cr3t-value-123" {
					found = true
				}
			}
		}
		if !found {
			t.Fatal("the app container did not get its env")
		}
	})
	t.Run("database url and password never reach the log", func(t *testing.T) {
		const pw = "dbpassw0rd-aaaa1111"
		url := "postgres://app:" + pw + "@main:5432/app?sslmode=disable"
		e := setup(t)
		e.rt.p.Env = overlayEnv{
			env:     map[string]string{"DATABASE_URL": url},
			secrets: []string{url, pw},
			notes:   []string{"env DATABASE_URL is replaced by a database link"},
		}
		e.docker.ProbeExit, e.docker.ProbeLogs = 1, "app said "+url+" and "+pw
		id := e.deployment(t)
		if err := e.run(id); err != nil {
			t.Fatal(err)
		}
		log := e.logLines(t, id)
		if strings.Contains(log, pw) || strings.Contains(log, url) {
			t.Fatalf("database secret leaked:\n%s", log)
		}
		if !strings.Contains(log, "env DATABASE_URL is replaced by a database link") {
			t.Fatalf("the replaced-key note is missing:\n%s", log)
		}
		found := false
		for _, s := range e.docker.Specs {
			for _, kv := range s.Env {
				if kv == "DATABASE_URL="+url {
					found = true
				}
			}
		}
		if !found {
			t.Fatal("the app container did not get the database URL")
		}
	})
	t.Run("database that is not ready fails the deploy plainly", func(t *testing.T) {
		e := setup(t)
		e.rt.p.Env = overlayEnv{err: &DatabaseNotReadyError{Slug: "main", Status: "error", Detail: "The data volume is missing."}}
		id := e.deployment(t)
		if err := e.run(id); err != nil {
			t.Fatal(err)
		}
		st, msg := e.status(t, id)
		want := "Database `main` is not ready (error: The data volume is missing.). Fix it on the Databases page, then redeploy."
		if st != "failed" || msg != want {
			t.Fatalf("%s %q", st, msg)
		}
		if len(e.docker.CallsTo("CreateAndStart")) != 0 {
			t.Fatal("must not start a container without its database")
		}
	})
}

type overlayEnv struct {
	env     map[string]string
	secrets []string
	notes   []string
	err     error
}

func (o overlayEnv) LoadEnv(ctx context.Context, id uuid.UUID) (map[string]string, error) {
	e, _, _, err := o.LoadEnvOverlay(ctx, id)
	return e, err
}

func (o overlayEnv) LoadEnvOverlay(context.Context, uuid.UUID) (map[string]string, []string, []string, error) {
	return o.env, o.secrets, o.notes, o.err
}

func TestReconcile(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	live := e.deployment(t)
	if err := e.run(live); err != nil {
		t.Fatal(err)
	}
	liveName := ContainerName("web", live)
	net := "proj_" + e.project.String()

	// Traefik was recreated: it lost its network connection.
	e.docker.Containers["modulo-traefik-1"].Networks = map[string]bool{}
	// A failed deployment's container left by a crash, an orphan whose
	// deployment row is gone, a superseded container still inside its grace
	// period, an unrelated container, a stale probe and a stale route.
	failed := e.deployment(t)
	if _, err := e.pool.Exec(ctx, `UPDATE deployments SET status = 'failed', finished_at = now() - interval '1 hour' WHERE id = $1`, failed); err != nil {
		t.Fatal(err)
	}
	failedName := ContainerName("web", failed)
	mk := func(name string, labels map[string]string) {
		e.docker.Containers[name] = &dockerx.FakeContainer{ID: "x-" + name, Running: true, Spec: dockerx.ContainerSpec{Name: name, Labels: labels}, Networks: map[string]bool{net: true}}
	}
	mk(failedName, map[string]string{"modulo.app": "web", "modulo.deployment": failed.String()})
	orphanDep := uuid.NewString()
	mk("modulo-gone-deadbeef", map[string]string{"modulo.app": "gone", "modulo.deployment": orphanDep})
	recent := e.deployment(t)
	if _, err := e.pool.Exec(ctx, `UPDATE deployments SET status = 'superseded', finished_at = now() WHERE id = $1`, recent); err != nil {
		t.Fatal(err)
	}
	recentName := ContainerName("web", recent)
	mk(recentName, map[string]string{"modulo.app": "web", "modulo.deployment": recent.String()})
	mk("some-other-thing", map[string]string{"owner": "someone"})
	mk("modulo-probe-old", map[string]string{"modulo.probe": "1", "modulo.deployment": orphanDep})
	e.docker.NextState = map[string]dockerx.ContainerState{
		"modulo-probe-old": {Exists: true, Running: true, StartedAt: time.Now().Add(-time.Hour)},
	}
	e.router.Routes["ghost"] = Route{AppSlug: "ghost", ContainerName: "modulo-ghost-aa", Port: 80}

	if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	if !e.docker.Containers["modulo-traefik-1"].Networks[net] {
		t.Error("traefik was not reconnected to the project network")
	}
	for _, gone := range []string{failedName, "modulo-gone-deadbeef", "modulo-probe-old"} {
		if _, ok := e.docker.Containers[gone]; ok {
			t.Errorf("%s should have been removed", gone)
		}
	}
	for _, kept := range []string{liveName, recentName, "some-other-thing"} {
		if _, ok := e.docker.Containers[kept]; !ok {
			t.Errorf("%s must be left alone", kept)
		}
	}
	if _, ok := e.router.Routes["ghost"]; ok {
		t.Error("the route with no matching app was not removed")
	}
	if e.router.Routes["web"].ContainerName != liveName {
		t.Error("the live app's route must be untouched")
	}

	// A live app whose container is gone is reported, not "fixed".
	delete(e.docker.Containers, liveName)
	callsBefore := len(e.router.Calls)
	startsBefore := len(e.docker.CallsTo("CreateAndStart")) + len(e.docker.CallsTo("StartContainer"))
	if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	if len(e.docker.CallsTo("CreateAndStart"))+len(e.docker.CallsTo("StartContainer")) != startsBefore {
		t.Error("reconcile must not start containers")
	}
	// It does rewrite a route that already points at the live container
	// (the writer skips an identical file), but never to another target.
	for _, c := range e.router.Calls[callsBefore:] {
		if c != "Write web "+liveName {
			t.Errorf("unexpected route call %q", c)
		}
	}
	if e.router.Routes["web"].ContainerName != liveName {
		t.Error("the route target changed")
	}
}

func TestSubnetAssignmentIsStableAndUnique(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	var ids []uuid.UUID
	for i := range 5 {
		ids = append(ids, testdb.Project(t, pool, fmt.Sprintf("p%d", i)))
	}
	got := make(chan int, len(ids))
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := AssignSubnet(ctx, pool, id)
			if err != nil {
				t.Error(err)
			}
			got <- n
		}()
	}
	wg.Wait()
	close(got)
	seen := map[int]bool{}
	for n := range got {
		if n < 1 || n > 5 || seen[n] {
			t.Fatalf("index %d is out of range or duplicated (seen %v)", n, seen)
		}
		seen[n] = true
	}
	again, err := AssignSubnet(ctx, pool, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	var stored int
	_ = pool.QueryRow(ctx, `SELECT subnet_index FROM projects WHERE id = $1`, ids[0]).Scan(&stored)
	if again != stored {
		t.Fatalf("second call returned %d, stored %d", again, stored)
	}
}

// COMMIT ran on the server but its result was lost (the connection or the
// context ended). The rows say the new deployment is live, so the new container
// must stay: abandon must not remove it.
func TestLostCommitResultKeepsTheLiveVersion(t *testing.T) {
	e := setup(t)
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	second := e.deployment(t)
	e.rt.afterCommit = func() error { return errors.New("connection reset by peer") }
	if err := e.run(second); err != nil {
		t.Fatalf("a deployment the rows call live reported %v", err)
	}
	if st, _ := e.status(t, second); st != "live" {
		t.Fatalf("status %s, want live", st)
	}
	c2 := ContainerName("web", second)
	if _, ok := e.docker.Containers[c2]; !ok {
		t.Fatal("the new container was removed although the rows say it is live")
	}
	if e.router.Routes["web"].ContainerName != c2 {
		t.Fatalf("route %+v, want the new container", e.router.Routes["web"])
	}
}

// The result is lost AND the status cannot be read: nothing is undone, and
// reconcile settles it in either outcome.
func TestUnknownCommitLeavesBothContainersAndReconcileSettlesIt(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	c1 := ContainerName("web", first)
	second := e.deployment(t)
	c2 := ContainerName("web", second)
	e.rt.afterCommit = func() error {
		_, _ = e.pool.Exec(ctx, `ALTER TABLE deployments RENAME TO deployments_x`) // the re-read fails
		return errors.New("connection reset by peer")
	}
	err := e.run(second)
	_, _ = e.pool.Exec(ctx, `ALTER TABLE IF EXISTS deployments_x RENAME TO deployments`)
	if err == nil {
		t.Fatal("an unknown commit result must be returned so the job is retried")
	}
	if _, ok := e.docker.Containers[c2]; !ok {
		t.Fatal("the new container was removed with an unknown commit result")
	}
	if _, ok := e.docker.Containers[c1]; !ok {
		t.Fatal("the old container was removed with an unknown commit result")
	}
	if e.router.Routes["web"].ContainerName != c2 {
		t.Fatalf("route %+v was changed", e.router.Routes["web"])
	}

	// Outcome A: the commit had happened (the rows say second is live, first superseded).
	e.rt.afterCommit = nil
	if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.status(t, second); st != "live" {
		t.Fatalf("setup: second is %s", st)
	}
	if e.router.Routes["web"].ContainerName != c2 {
		t.Fatal("reconcile moved the route away from the live deployment")
	}
	if _, ok := e.docker.Containers[c2]; !ok {
		t.Fatal("reconcile removed the live container")
	}
	if _, err := e.pool.Exec(ctx, `UPDATE deployments SET finished_at = now() - interval '1 hour' WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.docker.Containers[c1]; ok {
		t.Error("outcome A: the superseded old container was not removed after its grace")
	}

	// Outcome B: the commit had NOT happened: first is still the live one, the
	// route (moved to the new container) goes back and the abandoned container goes.
	e2 := setup(t)
	f1 := e2.deployment(t)
	if err := e2.run(f1); err != nil {
		t.Fatal(err)
	}
	k1 := ContainerName("web", f1)
	f2 := e2.deployment(t)
	k2 := ContainerName("web", f2)
	e2.rt.afterCommit = func() error {
		_, _ = e2.pool.Exec(ctx, `ALTER TABLE deployments RENAME TO deployments_x`) // the re-read fails
		return errors.New("connection reset by peer")
	}
	_ = e2.run(f2)
	_, _ = e2.pool.Exec(ctx, `ALTER TABLE IF EXISTS deployments_x RENAME TO deployments`)
	// It turns out the transaction had rolled back.
	_, _ = e2.pool.Exec(ctx, `UPDATE deployments SET status='failed', finished_at = now() - interval '1 hour' WHERE id=$1`, f2)
	_, _ = e2.pool.Exec(ctx, `UPDATE deployments SET status='live' WHERE id=$1`, f1)
	_, _ = e2.pool.Exec(ctx, `UPDATE apps SET current_deployment_id=$1 WHERE id=$2`, f1, e2.app)
	if e2.router.Routes["web"].ContainerName == k1 {
		t.Fatal("setup: the failed cutover already restored the route")
	}
	e2.rt.afterCommit = nil
	if err := e2.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	if e2.router.Routes["web"].ContainerName != k1 {
		t.Errorf("outcome B: route %+v, want it back on the live container", e2.router.Routes["web"])
	}
	if _, ok := e2.docker.Containers[k2]; ok {
		t.Error("outcome B: the failed deployment's container was not removed")
	}
	if _, ok := e2.docker.Containers[k1]; !ok {
		t.Error("outcome B: the live container is gone")
	}
}
