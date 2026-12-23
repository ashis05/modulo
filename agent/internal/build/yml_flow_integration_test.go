//go:build integration

package build_test

// modulo.yml end to end, as far as the fake harness goes: a build whose checkout
// holds modulo.yml creates and links a database, the database_create job runs
// through the real dbmgr service against the fake Docker, and the deploy puts
// a DATABASE_URL in the container's environment.
//
// It stops at the network edge: the fake Docker starts no Postgres, so the URL
// is checked for its shape, host, user and that its password is the one sealed
// on the row, never for a real connection. The real-Postgres checks of the
// created database live in dbmgr's real_integration_test.go (Docker needed).

import (
	"context"
	"net/url"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/build"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

func (f *flow) buildLog(buildID uuid.UUID) string {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `SELECT line FROM build_log_lines WHERE build_id = $1 ORDER BY seq`, buildID)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			f.t.Fatal(err)
		}
		b.WriteString(l + "\n")
	}
	return b.String()
}

func TestFlowModuloYmlBuildToDeployWithDatabaseURL(t *testing.T) {
	f := newFlow(t, &deps.Gate{})
	ctx := context.Background()
	solve := func(context.Context, build.SolveParams) error { return nil }
	f.build = build.NewFlowHandlerFiles(f.d, map[string]string{"modulo.yml": "databases:\n  postgres: 18\n"}, solve)

	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	f.docker.ImageUsers = map[string]string{img.Ref: "postgres"}

	// 1. The build creates and links the database and still queues the deploy.
	job := f.runBuild(1)
	buildID := f.buildOf(f.depID(job))
	log := f.buildLog(buildID)
	if !strings.Contains(log, "Created database `postgres` (Postgres 18)") || !strings.Contains(log, "Linked `postgres` to this app as DATABASE_URL") {
		t.Fatalf("build log:\n%s", log)
	}
	if n := testdb.Count(t, f.pool, `SELECT 1 FROM audit_log WHERE action = 'database.created' AND metadata->>'build_id' = '`+buildID.String()+`' AND metadata->>'commit_sha' = '`+shaN(1)+`'`); n != 1 {
		t.Fatalf("audit rows with the build and commit: %d", n)
	}
	var dbJob db.Job
	if err := f.pool.QueryRow(ctx, `SELECT id, type, payload, project_id, requested_by FROM jobs WHERE type = 'database_create'`).
		Scan(&dbJob.ID, &dbJob.Type, &dbJob.Payload, &dbJob.ProjectID, &dbJob.RequestedBy); err != nil {
		t.Fatal(err)
	}
	if dbJob.RequestedBy.Valid {
		t.Fatal("the modulo.yml create job has a requester")
	}

	// 2. The create job (real service, fake Docker) makes the database ready.
	if err := f.h["database_create"](ctx, dbJob); err != nil {
		t.Fatalf("database_create: %v", err)
	}
	var status string
	if err := f.pool.QueryRow(ctx, `SELECT status FROM databases WHERE slug = 'postgres'`).Scan(&status); err != nil || status != "ready" {
		t.Fatalf("database status %q, %v", status, err)
	}

	// 3. The deploy injects DATABASE_URL built from the sealed password.
	if err := f.deploy(job); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	dep := f.depID(job)
	if f.status(dep) != "live" {
		t.Fatalf("deployment is %s", f.status(dep))
	}
	c := f.container(dep)
	got := envKeyValues(c, "DATABASE_URL")
	if len(got) != 1 {
		t.Fatalf("DATABASE_URL in the container: %v", got)
	}
	u, err := url.Parse(strings.TrimPrefix(got[0], "DATABASE_URL="))
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	var sealed []byte
	var keyID string
	if err := f.pool.QueryRow(ctx, `SELECT sealed_password, key_id FROM databases WHERE slug = 'postgres'`).Scan(&sealed, &keyID); err != nil {
		t.Fatal(err)
	}
	want, err := f.d.Secrets.OpenSealed(sealed, keyID)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "postgres" || u.Host != "postgres:5432" || u.User.Username() != "app" || pw == "" || pw != want.Value() {
		t.Fatalf("DATABASE_URL has the wrong shape: scheme %s host %s user %s", u.Scheme, u.Host, u.User.Username())
	}
	// The database container is on the project network, the app's is not on any other.
	if c.Spec.Network != dockerx.NetworkName(f.proj.String()) {
		t.Fatalf("app network %s", c.Spec.Network)
	}
	// Nothing logged leaks the password: build log, agent log.
	for name, text := range map[string]string{"build log": log, "agent log": f.logs.String()} {
		if strings.Contains(text, pw) {
			t.Errorf("the %s contains the database password", name)
		}
	}

	// 4. A second push of the same file changes nothing and still deploys.
	job2 := f.runBuild(2)
	if testdb.Count(t, f.pool, `SELECT 1 FROM databases`) != 1 || testdb.Count(t, f.pool, `SELECT 1 FROM database_links`) != 1 ||
		testdb.Count(t, f.pool, `SELECT 1 FROM jobs WHERE type = 'database_create'`) != 1 {
		t.Fatal("the second push wrote database rows")
	}
	if err := f.deploy(job2); err != nil {
		t.Fatalf("second deploy: %v", err)
	}
	if got := envKeyValues(f.container(f.depID(job2)), "DATABASE_URL"); len(got) != 1 {
		t.Fatalf("second deploy lost DATABASE_URL: %v", got)
	}
}

func TestFlowModuloYmlProblemFailsTheBuildAndKeepsServing(t *testing.T) {
	f := newFlow(t, &deps.Gate{})
	ctx := context.Background()
	solve := func(context.Context, build.SolveParams) error { return nil }

	// A good first deploy with no modulo.yml at all.
	job := f.runBuild(1)
	if err := f.deploy(job); err != nil {
		t.Fatal(err)
	}
	live := f.current()

	// Then a push whose modulo.yml is invalid: the build fails, nothing is created.
	f.build = build.NewFlowHandlerFiles(f.d, map[string]string{"modulo.yml": "ports: [80]\n"}, solve)
	f.gh.mu.Lock()
	f.gh.sha = shaN(2)
	f.gh.mu.Unlock()
	id := testdb.Build(t, f.pool, f.app)
	if err := f.build(ctx, db.Job{Payload: []byte(`{"build_id":"` + id.String() + `"}`)}); err != nil {
		t.Fatalf("a bad file must be a handled failure, got %v", err)
	}
	var status, msg string
	if err := f.pool.QueryRow(ctx, `SELECT status, coalesce(error, '') FROM builds WHERE id = $1`, id).Scan(&status, &msg); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(msg, "unknown key `ports`") || strings.Contains(msg, "\n") {
		t.Fatalf("build %s: %q", status, msg)
	}
	if !strings.Contains(f.buildLog(id), "modulo.yml: line 1: unknown key `ports`") {
		t.Fatalf("log:\n%s", f.buildLog(id))
	}
	if testdb.Count(t, f.pool, `SELECT 1 FROM databases`) != 0 || f.current() != live {
		t.Fatal("a failed modulo.yml changed the database table or the live deployment")
	}
}

// A build ignores a version 2 file. It says so in the log (one line,
// by whether the repo is connected), still builds, and never creates or links a
// database from it.
func TestFlowModuloYmlVersion2IsIgnoredByTheBuild(t *testing.T) {
	run := func(t *testing.T, connect bool) string {
		f := newFlow(t, &deps.Gate{})
		solve := func(context.Context, build.SolveParams) error { return nil }
		f.build = build.NewFlowHandlerFiles(f.d, map[string]string{"modulo.yml": "version: 2\napps:\n  web:\n    port: 9000\ndatabases:\n  main: {type: postgres}\n"}, solve)
		if connect {
			if _, err := f.pool.Exec(context.Background(),
				`INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 50, 'main')`, f.proj); err != nil {
				t.Fatal(err)
			}
		}
		job := f.runBuild(1)
		log := f.buildLog(f.buildOf(f.depID(job)))
		if testdb.Count(t, f.pool, `SELECT 1 FROM databases`) != 0 || testdb.Count(t, f.pool, `SELECT 1 FROM database_links`) != 0 {
			t.Fatal("a version 2 file created or linked a database in the build")
		}
		if strings.Contains(log, "newer than this Modulo understands") || strings.Contains(log, "Build failed") {
			t.Fatalf("the build failed on a version 2 file:\n%s", log)
		}
		return log
	}
	t.Run("not connected", func(t *testing.T) {
		if log := run(t, false); !strings.Contains(log, "connect this repo in the panel to use it") {
			t.Fatalf("log:\n%s", log)
		}
	})
	t.Run("connected", func(t *testing.T) {
		if log := run(t, true); !strings.Contains(log, "settings come from the connected modulo.yml") {
			t.Fatalf("log:\n%s", log)
		}
	})
}
