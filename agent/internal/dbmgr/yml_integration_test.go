//go:build integration

package dbmgr

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ymlEnv is a project with one app and an empty checkout directory.
type ymlEnv struct {
	t    *testing.T
	pool *pgxpool.Pool
	q    *db.Queries
	proj uuid.UUID
	app  YmlApp
}

func newYmlEnv(t *testing.T) *ymlEnv {
	t.Helper()
	pool, _ := testdb.New(t)
	e := &ymlEnv{t: t, pool: pool, q: db.New(pool)}
	e.proj = testdb.Project(t, pool, "proj")
	testdb.Installation(t, pool, 5, 50, "acme/site")
	e.app = e.addApp("web")
	return e
}

func (e *ymlEnv) addApp(slug string) YmlApp {
	id := testdb.App(e.t, e.pool, e.proj, slug, 50, "main")
	return YmlApp{ID: id, ProjectID: e.proj, Slug: slug, RootDir: ".", ProductionBranch: "main"}
}

func (e *ymlEnv) build(app YmlApp) YmlBuild {
	return YmlBuild{BuildID: testdb.Build(e.t, e.pool, app.ID), CommitSHA: strings.Repeat("a", 40), Branch: "main"}
}

// checkout writes files into a fresh directory.
func checkout(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func (e *ymlEnv) apply(app YmlApp, b YmlBuild, yml string) YmlResult {
	e.t.Helper()
	files := map[string]string{"Dockerfile": "FROM scratch"}
	if yml != "" {
		files["modulo.yml"] = yml
	}
	res, err := ApplyModuloYml(context.Background(), e.pool, checkout(e.t, files), app, b)
	if err != nil {
		e.t.Fatalf("apply: %v", err)
	}
	return res
}

func (e *ymlEnv) count(query string, args ...any) int {
	e.t.Helper()
	return testdb.Count(e.t, e.pool, query, args...)
}

func has(lines []string, sub string) bool {
	for _, l := range lines {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func noSecrets(t *testing.T, res YmlResult) {
	t.Helper()
	for _, l := range append(append([]string{}, res.Lines...), res.Problems...) {
		if strings.Contains(l, "://") || strings.Contains(strings.ToLower(l), "password") {
			t.Errorf("line looks like it holds a URL or password: %q", l)
		}
	}
}

func TestYmlNoFileChangesNothing(t *testing.T) {
	e := newYmlEnv(t)
	res := e.apply(e.app, e.build(e.app), "")
	if len(res.Lines) != 0 || len(res.Problems) != 0 {
		t.Fatalf("a repo without modulo.yml printed %+v", res)
	}
	if e.count(`SELECT 1 FROM databases`)+e.count(`SELECT 1 FROM audit_log`)+e.count(`SELECT 1 FROM jobs`) != 0 {
		t.Fatal("rows were written for a repo without modulo.yml")
	}
}

func TestYmlCreatesLinksAuditsAndIsIdempotent(t *testing.T) {
	e := newYmlEnv(t)
	b := e.build(e.app)
	res := e.apply(e.app, b, "databases:\n  postgres: 18\n  cache: {type: redis, env: CACHE_URL}\n")
	if len(res.Problems) != 0 {
		t.Fatalf("problems: %v", res.Problems)
	}
	noSecrets(t, res)
	if !has(res.Lines, "Created database `postgres` (Postgres 18)") || !has(res.Lines, "Linked `cache` to this app as CACHE_URL") {
		t.Fatalf("log: %v", res.Lines)
	}
	if n := e.count(`SELECT 1 FROM databases WHERE created_via = 'modulo_yml' AND source_app_id = $1 AND created_by IS NULL`, e.app.ID); n != 2 {
		t.Fatalf("%d yml databases", n)
	}
	if n := e.count(`SELECT 1 FROM database_links WHERE app_id = $1 AND env_key IN ('DATABASE_URL', 'CACHE_URL') AND created_by IS NULL`, e.app.ID); n != 2 {
		t.Fatalf("%d links", n)
	}
	// Same defaults as the panel's create: read the numbers from the panel's route file.
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "panel", "src", "server", "routes", "databases.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"postgres", "redis"} {
		m := regexp.MustCompile(kind + `: \{ versions: \[[^\]]*\], memoryMb: (\d+), cpuMillis: (\d+), diskQuotaMb: (\d+) \}`).FindSubmatch(src)
		if m == nil {
			t.Fatalf("panel KINDS entry for %s not found", kind)
		}
		if n := e.count(`SELECT 1 FROM databases WHERE kind = $1 AND memory_mb = $2::int AND cpu_millis = $3::int AND disk_quota_mb = $4::int`,
			kind, string(m[1]), string(m[2]), string(m[3])); n != 1 {
			t.Errorf("%s: the modulo.yml row does not match the panel's defaults %s", kind, m[1:])
		}
	}
	// One database_create job per database, with no requester and only the id in the payload.
	if n := e.count(`SELECT 1 FROM jobs WHERE type = 'database_create' AND requested_by IS NULL AND payload ? 'database_id' AND (SELECT count(*) FROM jsonb_object_keys(payload)) = 1`); n != 2 {
		t.Fatalf("%d create jobs", n)
	}
	// The audit rows carry the build id and commit, and no actor.
	if n := e.count(`SELECT 1 FROM audit_log WHERE action = 'database.created' AND actor_id IS NULL
	    AND metadata->>'build_id' = $1 AND metadata->>'commit_sha' = $2 AND metadata->>'via' = 'modulo_yml' AND metadata->>'app' = $3`,
		b.BuildID.String(), b.CommitSHA, e.app.ID.String()); n != 2 {
		t.Fatalf("%d audit rows with build and commit", n)
	}

	// A second push, and a retried build, change nothing.
	before := e.count(`SELECT 1 FROM audit_log`)
	for i := 0; i < 2; i++ {
		res = e.apply(e.app, b, "databases:\n  postgres: 18\n  cache: {type: redis, env: CACHE_URL}\n")
		if len(res.Problems) != 0 || has(res.Lines, "Created") || has(res.Lines, "Linked") {
			t.Fatalf("repeat %d: %+v", i, res)
		}
	}
	if e.count(`SELECT 1 FROM databases`) != 2 || e.count(`SELECT 1 FROM database_links`) != 2 ||
		e.count(`SELECT 1 FROM jobs WHERE type = 'database_create'`) != 2 || e.count(`SELECT 1 FROM audit_log`) != before {
		t.Fatal("a repeat wrote rows")
	}
}

func TestYmlTwoAppsShareADatabase(t *testing.T) {
	e := newYmlEnv(t)
	other := e.addApp("worker")
	e.apply(e.app, e.build(e.app), "databases:\n  main: {type: postgres}\n")
	res := e.apply(other, e.build(other), "databases:\n  main: {type: postgres}\n")
	if len(res.Problems) != 0 || has(res.Lines, "Created") || !has(res.Lines, "Linked `main`") {
		t.Fatalf("second app: %+v", res)
	}
	if e.count(`SELECT 1 FROM databases`) != 1 || e.count(`SELECT 1 FROM database_links`) != 2 {
		t.Fatal("the database was not shared")
	}
	// Linking an existing database is audited with the build, and creates no job.
	if e.count(`SELECT 1 FROM audit_log WHERE action = 'database.linked' AND metadata->>'build_id' IS NOT NULL`) != 1 ||
		e.count(`SELECT 1 FROM jobs WHERE type = 'database_create'`) != 1 {
		t.Fatal("audit or jobs wrong for the shared link")
	}
}

func TestYmlTwoBuildsAtTheSameTime(t *testing.T) {
	e := newYmlEnv(t)
	apps := []YmlApp{e.app, e.addApp("worker"), e.addApp("worker-b"), e.addApp("cron-job")}
	builds := make([]YmlBuild, len(apps))
	for i, a := range apps {
		builds[i] = e.build(a)
	}
	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for i := range apps {
		for rep := 0; rep < 2; rep++ { // each app also retried at once
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				files := map[string]string{"modulo.yml": "databases:\n  main: {type: postgres}\n  cache: {type: redis}\n"}
				res, err := ApplyModuloYml(context.Background(), e.pool, checkout(t, files), apps[i], builds[i])
				if err != nil || len(res.Problems) > 0 {
					errs <- fmt.Sprintf("app %d: %v %v", i, err, res.Problems)
				}
			}(i)
		}
	}
	wg.Wait()
	close(errs)
	for m := range errs {
		t.Error(m)
	}
	if e.count(`SELECT 1 FROM databases`) != 2 || e.count(`SELECT 1 FROM database_links`) != 8 ||
		e.count(`SELECT 1 FROM jobs WHERE type = 'database_create'`) != 2 || e.count(`SELECT 1 FROM audit_log WHERE action = 'database.created'`) != 2 {
		t.Fatalf("concurrent builds: %d dbs, %d links, %d jobs",
			e.count(`SELECT 1 FROM databases`), e.count(`SELECT 1 FROM database_links`), e.count(`SELECT 1 FROM jobs`))
	}
}

func TestYmlConflictsFailWithOneLineAndWriteNothing(t *testing.T) {
	ctx := context.Background()
	type tc struct {
		name  string
		setup func(e *ymlEnv)
		yml   string
		want  string
	}
	insert := func(e *ymlEnv, slug, kind, version, status string) {
		_, err := e.pool.Exec(ctx, `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb, status)
			VALUES ($1, $2, $3, $4, 128, 500, 512, $5)`, e.proj, slug, kind, version, status)
		if err != nil {
			t.Fatal(err)
		}
	}
	cases := []tc{
		{"another kind", func(e *ymlEnv) { insert(e, "main", "redis", "7", "creating") },
			"databases:\n  main: {type: postgres}\n", "already exists as Redis"},
		{"in error", func(e *ymlEnv) { insert(e, "main", "postgres", "18", "error") },
			"databases:\n  main: {type: postgres}\n", "is in an error state"},
		{"deleting", func(e *ymlEnv) { insert(e, "main", "postgres", "18", "deleting") },
			"databases:\n  main: {type: postgres}\n", "is being deleted"},
		{"env var in use", func(e *ymlEnv) {
			if _, err := e.pool.Exec(ctx, `INSERT INTO env_vars (project_id, app_id, key, sealed_value, key_id) VALUES ($1, NULL, 'DATABASE_URL', '\x00', 'k')`, e.proj); err != nil {
				t.Fatal(err)
			}
		}, "databases:\n  main: {type: postgres}\n", "environment variable named DATABASE_URL already exists"},
		{"three new in one build", func(e *ymlEnv) {},
			"databases:\n  a: {type: redis, env: A_URL}\n  b: {type: redis, env: B_URL}\n  c: {type: redis, env: C_URL}\n", "would create 3 new databases"},
		{"double hyphen", func(e *ymlEnv) {}, "databases:\n  a--b: {type: redis}\n", "is not valid"},
		{"invalid file", func(e *ymlEnv) {}, "ports: [80]\n", "unknown key `ports`"},
		{"version 3", func(e *ymlEnv) {}, "version: 3\ndatabases:\n  postgres:\n", "newer than this Modulo understands"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newYmlEnv(t)
			c.setup(e)
			dbs, links, jobs, audits := e.count(`SELECT 1 FROM databases`), 0, 0, 0
			res := e.apply(e.app, e.build(e.app), c.yml)
			if len(res.Problems) == 0 || !has(res.Problems, c.want) {
				t.Fatalf("want a problem containing %q, got %+v", c.want, res)
			}
			noSecrets(t, res)
			for _, p := range res.Problems {
				if strings.Contains(p, "\n") {
					t.Fatalf("a problem spans lines: %q", p)
				}
			}
			if e.count(`SELECT 1 FROM databases`) != dbs || e.count(`SELECT 1 FROM database_links`) != links ||
				e.count(`SELECT 1 FROM jobs`) != jobs || e.count(`SELECT 1 FROM audit_log`) != audits {
				t.Fatal("a failed modulo.yml wrote rows")
			}
		})
	}
}

func TestYmlOtherVersionWarnsAndLinks(t *testing.T) {
	e := newYmlEnv(t)
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb, status)
		VALUES ($1, 'main', 'postgres', '17', 512, 1000, 2048, 'creating')`, e.proj); err != nil {
		t.Fatal(err)
	}
	res := e.apply(e.app, e.build(e.app), "databases:\n  main: {type: postgres, version: 18}\n")
	if len(res.Problems) != 0 {
		t.Fatal(res.Problems)
	}
	if !has(res.Lines, "asks for Postgres 18 but `main` is Postgres 17. Modulo does not upgrade databases yet. Linked as is.") ||
		e.count(`SELECT 1 FROM database_links`) != 1 || e.count(`SELECT 1 FROM jobs`) != 0 {
		t.Fatalf("%+v", res)
	}
}

func TestYmlLinkNameTakenByAnotherDatabase(t *testing.T) {
	e := newYmlEnv(t)
	e.apply(e.app, e.build(e.app), "databases:\n  first: {type: postgres}\n")
	res := e.apply(e.app, e.build(e.app), "databases:\n  second: {type: postgres}\n")
	if !has(res.Problems, "Variable DATABASE_URL is already set by database `first`") {
		t.Fatalf("%+v", res)
	}
	if e.count(`SELECT 1 FROM databases`) != 1 {
		t.Fatal("second was created")
	}
}

func TestYmlRemovingALineNeverRemoves(t *testing.T) {
	e := newYmlEnv(t)
	e.apply(e.app, e.build(e.app), "databases:\n  main: {type: postgres}\n  cache: {type: redis}\n")
	res := e.apply(e.app, e.build(e.app), "databases:\n  main: {type: postgres}\n")
	if !has(res.Lines, "`cache` is linked but no longer in modulo.yml. Modulo does not remove it.") {
		t.Fatalf("%+v", res)
	}
	if e.count(`SELECT 1 FROM databases`) != 2 || e.count(`SELECT 1 FROM database_links`) != 2 {
		t.Fatal("something was removed")
	}
	// Dropping the file entirely is a quiet no-op too.
	res = e.apply(e.app, e.build(e.app), "")
	if len(res.Lines)+len(res.Problems) != 0 || e.count(`SELECT 1 FROM database_links`) != 2 {
		t.Fatalf("%+v", res)
	}
}

func TestYmlCaps(t *testing.T) {
	ctx := context.Background()
	exec := func(e *ymlEnv, q string, a ...any) {
		if _, err := e.pool.Exec(ctx, q, a...); err != nil {
			t.Fatal(err)
		}
	}
	redisIn := func(e *ymlEnv, project uuid.UUID, n int, via string) {
		for i := 0; i < n; i++ {
			exec(e, `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb, created_via)
				VALUES ($1, $2, 'redis', '7', 128, 500, 512, $3)`, project, fmt.Sprintf("r%d", i), via)
		}
	}
	t.Run("per day", func(t *testing.T) {
		e := newYmlEnv(t)
		redisIn(e, e.proj, 4, "modulo_yml")
		res := e.apply(e.app, e.build(e.app), "databases:\n  fifth: {type: redis}\n")
		if !has(res.Problems, "already created 4 databases in this project in the last 24 hours") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("old ones do not count against the day", func(t *testing.T) {
		e := newYmlEnv(t)
		redisIn(e, e.proj, 3, "modulo_yml")
		exec(e, `UPDATE databases SET created_at = now() - interval '25 hours'`)
		res := e.apply(e.app, e.build(e.app), "databases:\n  fresh: {type: redis}\n")
		if len(res.Problems) != 0 {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("per project (SQL)", func(t *testing.T) {
		e := newYmlEnv(t)
		redisIn(e, e.proj, 4, "panel")
		res := e.apply(e.app, e.build(e.app), "databases:\n  fifth: {type: redis}\n")
		if !has(res.Problems, "database limit per project reached") {
			t.Fatalf("%+v", res)
		}
		if e.count(`SELECT 1 FROM databases`) != 4 {
			t.Fatal("a database was created over the cap")
		}
	})
	t.Run("platform (SQL)", func(t *testing.T) {
		e := newYmlEnv(t)
		for i := 0; i < 3; i++ {
			p := testdb.Project(t, e.pool, fmt.Sprintf("other%d", i))
			redisIn(e, p, 4, "panel")
		}
		res := e.apply(e.app, e.build(e.app), "databases:\n  main: {type: redis}\n")
		if !has(res.Problems, "database limit on this platform reached") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("disk budget (SQL)", func(t *testing.T) {
		e := newYmlEnv(t)
		for i := 0; i < 5; i++ {
			exec(e, `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb)
				VALUES ($1, $2, 'postgres', '18', 128, 500, 2048)`, testdb.Project(t, e.pool, fmt.Sprintf("p%d", i)), "x")
		}
		res := e.apply(e.app, e.build(e.app), "databases:\n  big: {type: postgres}\n")
		if !has(res.Problems, "database disk budget exhausted") {
			t.Fatalf("%+v", res)
		}
	})
}

func TestYmlFileHandling(t *testing.T) {
	e := newYmlEnv(t)
	ctx := context.Background()
	run := func(app YmlApp, dir string) YmlResult {
		res, err := ApplyModuloYml(ctx, e.pool, dir, app, e.build(app))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	t.Run("root file ignored when the app has a subfolder", func(t *testing.T) {
		app := e.app
		app.RootDir = "sub"
		res := run(app, checkout(t, map[string]string{"modulo.yml": "databases:\n  postgres:\n", "sub/Dockerfile": "FROM scratch"}))
		if len(res.Lines) != 1 || !has(res.Lines, "at the repository root is ignored") || len(res.Problems) != 0 {
			t.Fatalf("%+v", res)
		}
		if e.count(`SELECT 1 FROM databases`) != 0 {
			t.Fatal("created from the wrong file")
		}
	})
	t.Run("the subfolder file is used", func(t *testing.T) {
		app := e.app
		app.RootDir = "sub"
		res := run(app, checkout(t, map[string]string{"sub/modulo.yml": "databases:\n  postgres:\n"}))
		if len(res.Problems) != 0 || !has(res.Lines, "Created database `postgres`") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("a symlink to /etc/passwd", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Symlink("/etc/passwd", filepath.Join(dir, "modulo.yml")); err != nil {
			t.Fatal(err)
		}
		res := run(e.app, dir)
		if len(res.Problems) != 1 || !strings.Contains(res.Problems[0], "symlink") {
			t.Fatalf("%+v", res)
		}
		if strings.Contains(strings.Join(res.Problems, ""), "root:") {
			t.Fatal("file content leaked")
		}
	})
	t.Run("a symlinked folder", func(t *testing.T) {
		dir := t.TempDir()
		outside := checkout(t, map[string]string{"modulo.yml": "databases:\n  postgres:\n"})
		if err := os.Symlink(outside, filepath.Join(dir, "sub")); err != nil {
			t.Fatal(err)
		}
		app := e.app
		app.RootDir = "sub"
		res := run(app, dir)
		if len(res.Problems) != 1 || !strings.Contains(res.Problems[0], "symlink") {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("too large", func(t *testing.T) {
		res := run(e.app, checkout(t, map[string]string{"modulo.yml": "# " + strings.Repeat("x", 9000) + "\n"}))
		if len(res.Problems) != 1 {
			t.Fatalf("%+v", res)
		}
	})
}

func TestYmlRequesterAndBranch(t *testing.T) {
	e := newYmlEnv(t)
	viewer := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, viewer, "viewer")
	dev := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, dev, "developer")
	stranger := testdb.User(t, e.pool, false)
	yml := "databases:\n  postgres:\n"

	for _, who := range []uuid.UUID{viewer, stranger} {
		b := e.build(e.app)
		b.RequestedBy = uuid.NullUUID{UUID: who, Valid: true}
		res := e.apply(e.app, b, yml)
		if !has(res.Problems, "may not create databases here") {
			t.Fatalf("%+v", res)
		}
	}
	if e.count(`SELECT 1 FROM databases`) != 0 {
		t.Fatal("a viewer's build created a database")
	}

	// Blocked, or off the allowlist, since the build was queued: refused, even
	// with the role and even for platform admins.
	for name, tc := range map[string]struct {
		admin bool
		take  func(uuid.UUID)
	}{
		"blocked developer":        {false, func(u uuid.UUID) { testdb.Block(t, e.pool, u) }},
		"allow rule removed":       {false, func(u uuid.UUID) { testdb.DropAllow(t, e.pool, u) }},
		"blocked platform admin":   {true, func(u uuid.UUID) { testdb.Block(t, e.pool, u) }},
		"admin without allow rule": {true, func(u uuid.UUID) { testdb.DropAllow(t, e.pool, u) }},
	} {
		u := testdb.User(t, e.pool, tc.admin)
		testdb.Member(t, e.pool, e.proj, u, "developer")
		tc.take(u)
		b := e.build(e.app)
		b.RequestedBy = uuid.NullUUID{UUID: u, Valid: true}
		res := e.apply(e.app, b, yml)
		if !has(res.Problems, "blocked or no longer allowed") || e.count(`SELECT 1 FROM databases`) != 0 {
			t.Fatalf("%s: %+v", name, res)
		}
	}

	b := e.build(e.app)
	b.Branch = "feature"
	res := e.apply(e.app, b, yml)
	if len(res.Problems) != 0 || !has(res.Lines, "only creates databases for the production branch") || e.count(`SELECT 1 FROM databases`) != 0 {
		t.Fatalf("non-production build: %+v", res)
	}

	b = e.build(e.app)
	b.RequestedBy = uuid.NullUUID{UUID: dev, Valid: true}
	res = e.apply(e.app, b, yml)
	if len(res.Problems) != 0 || e.count(`SELECT 1 FROM databases`) != 1 {
		t.Fatalf("developer's build: %+v", res)
	}
	// The job never carries the requester: the agent runs it as an modulo.yml creation.
	if e.count(`SELECT 1 FROM jobs WHERE type = 'database_create' AND requested_by IS NULL`) != 1 {
		t.Fatal("the create job has a requester")
	}
}

// A version 2 file is ignored by the build with a note; nothing is created.
func TestYmlVersion2IsIgnored(t *testing.T) {
	e := newYmlEnv(t)
	app := e.app
	app.RepoID = 50
	const v2 = "version: 2\napps:\n  web:\ndatabases:\n  main: {type: postgres}\n"
	res := e.apply(app, e.build(app), v2)
	if len(res.Problems) != 0 || !has(res.Lines, "connect this repo in the panel to use it") || e.count(`SELECT 1 FROM databases`) != 0 {
		t.Fatalf("%+v", res)
	}
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 50, 'main')`, e.proj); err != nil {
		t.Fatal(err)
	}
	res = e.apply(app, e.build(app), v2)
	if len(res.Problems) != 0 || !has(res.Lines, "settings come from the connected modulo.yml") || e.count(`SELECT 1 FROM databases`) != 0 {
		t.Fatalf("%+v", res)
	}
}
