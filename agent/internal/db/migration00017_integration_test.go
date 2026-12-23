//go:build integration

package db_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

// These tests pin every refusal and every delete path of migration 00017
// (whole-project config and approvals).

const (
	sha1   = "0123456789abcdef0123456789abcdef01234567"
	hash64 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

type fix17 struct {
	*fix
}

func newFix17(t *testing.T) *fix17 { return &fix17{newFix(t)} }

func (f *fix17) must(q string, args ...any) {
	f.t.Helper()
	if err := f.exec(q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *fix17) one(q string, args ...any) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), q, args...).Scan(&id); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
	return id
}

func (f *fix17) source(project uuid.UUID, repo int64) uuid.UUID {
	return f.one(`INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, $2, 'main') RETURNING id`, project, repo)
}

func (f *fix17) deployment(app uuid.UUID) uuid.UUID {
	b := testdb.Build(f.t, f.pool, app)
	return f.one(`INSERT INTO deployments (app_id, build_id, trigger, image_ref) VALUES ($1, $2, 'manual', 'x') RETURNING id`, app, b)
}

func (f *fix17) request(q string, args ...any) error { return f.exec(q, args...) }

const insReq = `INSERT INTO change_requests (project_id, kind, app_id, repo_id, branch, commit_sha, source_deployment_id, plan_hash, status, decided_at, config_source_id, plan)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb)`

type req struct {
	project uuid.UUID
	kind    string
	app     any
	repo    any
	branch  any
	sha     any
	srcDep  any
	hash    string
	status  string
	decided any
	source  any
	plan    string
}

func newReq(project uuid.UUID, kind string) req {
	return req{project: project, kind: kind, hash: hash64, status: "pending", plan: "[]"}
}

func (f *fix17) insert(r req) error {
	return f.exec(insReq, r.project, r.kind, r.app, r.repo, r.branch, r.sha, r.srcDep, r.hash, r.status, r.decided, r.source, r.plan)
}

func (f *fix17) push(project uuid.UUID, repo int64) req {
	r := newReq(project, "push")
	r.repo, r.branch, r.sha = repo, "main", sha1
	return r
}

func TestMigration17Sources(t *testing.T) {
	f := newFix17(t)
	a, b := f.project(), f.project()
	f.source(a, 100)
	refused(t, "second source on the repo, other project", f.exec(`INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 100, 'main')`, b), "config_sources_repo_uk")
	refused(t, "second source on the repo, same project", f.exec(`INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 100, 'dev')`, a), "config_sources_repo_uk")
	testdb.Installation(t, f.pool, 2, 101, "acme/api")
	for what, q := range map[string]string{
		"empty branch":   `INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 101, '')`,
		"long branch":    `INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 101, repeat('a', 256))`,
		"bad status":     `INSERT INTO config_sources (project_id, repo_id, branch, status) VALUES ($1, 101, 'm', 'weird')`,
		"bad sha":        `INSERT INTO config_sources (project_id, repo_id, branch, last_commit_sha) VALUES ($1, 101, 'm', 'ABC')`,
		"problems obj":   `INSERT INTO config_sources (project_id, repo_id, branch, problems) VALUES ($1, 101, 'm', '{}')`,
		"too many lines": `INSERT INTO config_sources (project_id, repo_id, branch, problems) VALUES ($1, 101, 'm', (SELECT jsonb_agg('x') FROM generate_series(1, 21)))`,
		"unknown repo":   `INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 999, 'm')`,
	} {
		refused(t, what, f.exec(q, a), "")
	}
	f.must(`INSERT INTO config_sources (project_id, repo_id, branch, status, last_commit_sha, problems) VALUES ($1, 101, 'm', 'invalid', $2, '["line 3: bad"]')`, a, sha1)
}

func TestMigration17RequestKinds(t *testing.T) {
	f := newFix17(t)
	p, q := f.project(), f.project()
	app := f.app(p, "web")
	other := f.app(f.project(), "other")
	dep := f.deployment(app)
	otherDep := f.deployment(other)
	srcP := f.source(p, 100)
	testdb.Installation(t, f.pool, 2, 101, "acme/api")
	srcQ := f.source(q, 101)

	ok := func(what string, r req) {
		t.Helper()
		if err := f.insert(r); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	bad := func(what string, r req, want string) {
		t.Helper()
		refused(t, what, f.insert(r), want)
	}

	ok("push", f.push(p, 100))
	r := f.push(p, 100)
	bad("second pending push, same repo and branch", r, "change_requests_one_pending_push")
	r.branch = "dev"
	ok("other branch", r)
	r = f.push(p, 100)
	r.status = "superseded"
	ok("superseded push beside the pending one", r)
	r.status = "failed"
	ok("failed push beside the pending one", r)

	r = f.push(p, 100)
	r.app = app
	bad("push with an app", r, "change_requests_kind_push")
	r = f.push(p, 100)
	r.repo = nil
	bad("push without repo", r, "change_requests_kind_push")
	r = f.push(p, 100)
	r.branch = nil
	bad("push without branch", r, "change_requests_kind_push")
	r = f.push(p, 100)
	r.sha = nil
	bad("push without commit", r, "change_requests_kind_push")
	r = f.push(p, 100)
	r.sha = "nothex"
	bad("push with a bad commit", r, "")
	r = f.push(p, 100)
	r.srcDep = dep
	bad("push with a source deployment", r, "")
	r = f.push(p, 4242)
	bad("push for an unknown repo", r, "")

	r = newReq(p, "build")
	r.app = app
	ok("build", r)
	r.sha = sha1
	ok("build with commit", r)
	r = newReq(p, "build")
	bad("build without app", r, "change_requests_kind_app")
	r.app = app
	r.repo, r.branch = int64(100), "main"
	bad("build with a repo and branch", r, "change_requests_kind_app")
	r = newReq(p, "build")
	r.app, r.srcDep = app, dep
	bad("build with a source deployment", r, "change_requests_kind_source")
	r = newReq(p, "build")
	r.app = app
	r.source = srcP
	bad("build with a config source", r, "change_requests_kind_app")

	for _, kind := range []string{"redeploy", "rollback"} {
		r = newReq(p, kind)
		r.app, r.srcDep = app, dep
		ok(kind, r)
		r.srcDep = nil
		bad(kind+" without a deployment while pending", r, "change_requests_kind_redeploy")
		r.status = "applying"
		r.decided = "2026-01-01"
		bad(kind+" without a deployment while applying", r, "change_requests_kind_redeploy")
		r.status = "applied"
		ok(kind+" without a deployment once applied", r)
		r = newReq(p, kind)
		r.app, r.srcDep = app, otherDep
		bad(kind+" of another app's deployment", r, "")
	}

	// Same project on app and request.
	r = newReq(q, "build")
	r.app = app
	bad("build of an app in another project", r, "")
	// Config source in the same project and repo.
	r = f.push(q, 101)
	r.source = srcP
	bad("push with another project's source", r, "")
	r = f.push(p, 100)
	r.branch = "other"
	r.source = srcQ
	bad("push with a source of another project and repo", r, "")
	r = f.push(p, 100)
	r.branch = "third"
	r.source = srcP
	ok("push with its own source", r)
}

// An admin's push is stored directly as applying, decided by the admin.
func TestMigration17AdminPushInsertedApplying(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	admin := testdb.User(t, f.pool, false)
	src := f.source(p, 100)
	if err := f.exec(`INSERT INTO change_requests (project_id, kind, repo_id, branch, commit_sha, config_source_id, requested_by, pusher_github_id, pusher_login, status, decided_by, decided_at, plan_hash, plan, decision_input)
VALUES ($1, 'push', 100, 'main', $2, $3, $4, 7, 'admin-login', 'applying', $4, now(), $5, '[{"type":"app_remove","app":"old"}]', '{"old":"delete"}')`, p, sha1, src, admin, hash64); err != nil {
		t.Fatalf("admin push as applying: %v", err)
	}
	// Without decided_at it is still refused.
	refused(t, "applying push without decided_at", f.exec(`INSERT INTO change_requests (project_id, kind, repo_id, branch, commit_sha, status, plan_hash) VALUES ($1, 'push', 100, 'dev', $2, 'applying', $3)`, p, sha1, hash64), "change_requests_decided_at")
	// It applies, then a later pending push for the same branch is still allowed.
	f.must(`UPDATE change_requests SET status = 'applied' WHERE status = 'applying'`)
	if err := f.insert(f.push(p, 100)); err != nil {
		t.Fatal(err)
	}
}

func TestMigration17RequestValues(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	app := f.app(p, "web")
	build := func() req { r := newReq(p, "build"); r.app = app; return r }
	bad := func(what string, r req, want string) {
		t.Helper()
		refused(t, what, f.insert(r), want)
	}
	r := build()
	r.hash = "xyz"
	bad("short hash", r, "")
	r.hash = strings.ToUpper(hash64)
	bad("upper-case hash", r, "")
	r = build()
	r.status = "weird"
	bad("unknown status", r, "")
	r = build()
	r.plan = `{"a":1}`
	bad("plan is an object", r, "")
	r.plan = "[" + strings.TrimSuffix(strings.Repeat("1,", 257), ",") + "]"
	bad("plan over the cap", r, "")
	r = build()
	r.plan = "[" + strings.TrimSuffix(strings.Repeat("1,", 256), ",") + "]"
	if err := f.insert(r); err != nil {
		t.Fatalf("plan at the cap: %v", err)
	}
	for _, st := range []string{"applying", "applied", "rejected"} {
		r = build()
		r.status = st
		bad(st+" without decided_at", r, "change_requests_decided_at")
		r.decided = "2026-01-01"
		if err := f.insert(r); err != nil {
			t.Fatalf("%s with decided_at: %v", st, err)
		}
	}
	for _, st := range []string{"superseded", "failed"} {
		r = build()
		r.status = st
		if err := f.insert(r); err != nil {
			t.Fatalf("%s without decided_at: %v", st, err)
		}
	}
	r = build()
	r.decided = "2026-01-01"
	bad("pending with decided_at", r, "change_requests_pending_undecided")
	f.must(`INSERT INTO change_requests (project_id, kind, app_id, plan_hash, decision_input) VALUES ($1, 'build', $2, $3, '{"a":"keep"}')`, p, app, hash64)
	refused(t, "decision_input array", f.exec(`INSERT INTO change_requests (project_id, kind, app_id, plan_hash, decision_input) VALUES ($1, 'build', $2, $3, '[]')`, p, app, hash64), "")
	refused(t, "long pusher login", f.exec(`INSERT INTO change_requests (project_id, kind, repo_id, branch, commit_sha, plan_hash, pusher_login) VALUES ($1, 'push', 100, 'm', $2, $3, repeat('a', 101))`, p, sha1, hash64), "")
}

func TestMigration17AppOwnership(t *testing.T) {
	f := newFix17(t)
	p, q := f.project(), f.project()
	testdb.Installation(t, f.pool, 2, 101, "acme/api")
	testdb.Installation(t, f.pool, 3, 102, "acme/third")
	src := f.source(p, 100)
	srcQ := f.source(q, 101)

	app := f.app(p, "web") // repo 100
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{root,port,health,health_timeout,memory,cpu,read_only,databases}' WHERE id = $2`, src, app)
	refused(t, "unknown field", f.exec(`UPDATE apps SET managed_fields = '{root,image}' WHERE id = $1`, app), "apps_managed_fields_known")
	refused(t, "source of another project", f.exec(`UPDATE apps SET config_source_id = $1 WHERE id = $2`, srcQ, app), "apps_config_source_fk")
	refused(t, "source of another repo", f.exec(`UPDATE apps SET config_source_id = $1 WHERE id = $2`, f.source(p, 102), app), "apps_config_source_fk")

	free := f.app(p, "free")
	refused(t, "fields without a source", f.exec(`UPDATE apps SET managed_fields = '{port}' WHERE id = $1`, free), "apps_managed_needs_source")
	f.must(`UPDATE apps SET config_source_id = $1 WHERE id = $2`, src, free) // owned, nothing written
	var n int
	if err := f.pool.QueryRow(context.Background(), `SELECT cardinality(managed_fields) FROM apps WHERE id = $1`, free).Scan(&n); err != nil || n != 0 {
		t.Fatalf("default managed_fields: %d %v", n, err)
	}

	// A source on another repo cannot own an app of this repo.
	other := f.app(q, "elsewhere") // repo 100, in project q
	refused(t, "app of another project and repo", f.exec(`UPDATE apps SET config_source_id = $1 WHERE id = $2`, srcQ, other), "apps_config_source_fk")
}

func TestMigration17LinkSourceSameProject(t *testing.T) {
	f := newFix17(t)
	p, q := f.project(), f.project()
	testdb.Installation(t, f.pool, 2, 101, "acme/api")
	src, srcQ := f.source(p, 100), f.source(q, 101)
	app := f.app(p, "web")
	d := f.dbID(p, "main")
	id := f.one(`INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, 'DATABASE_URL') RETURNING id`, d, app, p)
	f.must(`UPDATE database_links SET config_source_id = $1 WHERE id = $2`, src, id)
	refused(t, "link with another project's source", f.exec(`UPDATE database_links SET config_source_id = $1 WHERE id = $2`, srcQ, id), "database_links_config_source_fk")
}

// Deleting a source frees what it owned and keeps every project_id.
func TestMigration17DeleteSource(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	src := f.source(p, 100)
	app := f.app(p, "web")
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{port,memory}' WHERE id = $2`, src, app)
	d := f.dbID(p, "main")
	link := f.one(`INSERT INTO database_links (database_id, app_id, project_id, env_key, config_source_id) VALUES ($1, $2, $3, 'DATABASE_URL', $4) RETURNING id`, d, app, p, src)
	r := f.push(p, 100)
	r.source = src
	if err := f.insert(r); err != nil {
		t.Fatal(err)
	}
	f.must(`DELETE FROM config_sources WHERE id = $1`, src)

	var cs *uuid.UUID
	var proj uuid.UUID
	var mf []string
	if err := f.pool.QueryRow(context.Background(), `SELECT config_source_id, project_id, managed_fields FROM apps WHERE id = $1`, app).Scan(&cs, &proj, &mf); err != nil {
		t.Fatal(err)
	}
	if cs != nil || proj != p || len(mf) != 0 {
		t.Fatalf("app after the source went: source=%v project=%v fields=%v", cs, proj, mf)
	}
	if err := f.pool.QueryRow(context.Background(), `SELECT config_source_id, project_id FROM database_links WHERE id = $1`, link).Scan(&cs, &proj); err != nil || cs != nil || proj != p {
		t.Fatalf("link after the source went: %v %v %v", cs, proj, err)
	}
	if err := f.pool.QueryRow(context.Background(), `SELECT config_source_id, project_id FROM change_requests WHERE kind = 'push'`).Scan(&cs, &proj); err != nil || cs != nil || proj != p {
		t.Fatalf("request after the source went: %v %v %v", cs, proj, err)
	}
	// The request kept its CHECKs: still a valid push.
	if testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE kind = 'push' AND repo_id = 100 AND branch = 'main'`) != 1 {
		t.Fatal("push request lost its columns")
	}
	// The repo can be connected again.
	f.source(p, 100)
}

// A deployment can be deleted while a request waits on it: the request fails.
func TestMigration17DeleteDeployment(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	app := f.app(p, "web")
	dep := f.deployment(app)
	pend := f.one(`INSERT INTO change_requests (project_id, kind, app_id, source_deployment_id, plan_hash) VALUES ($1, 'redeploy', $2, $3, $4) RETURNING id`, p, app, dep, hash64)
	done := f.one(`INSERT INTO change_requests (project_id, kind, app_id, source_deployment_id, plan_hash, status, decided_at) VALUES ($1, 'rollback', $2, $3, $4, 'applied', now()) RETURNING id`, p, app, dep, hash64)
	f.must(`DELETE FROM deployments WHERE id = $1`, dep)

	var st string
	var src *uuid.UUID
	var msg *string
	if err := f.pool.QueryRow(context.Background(), `SELECT status, source_deployment_id, error FROM change_requests WHERE id = $1`, pend).Scan(&st, &src, &msg); err != nil {
		t.Fatal(err)
	}
	if st != "failed" || src != nil || msg == nil || *msg == "" {
		t.Fatalf("pending request after its deployment went: %s %v %v", st, src, msg)
	}
	if err := f.pool.QueryRow(context.Background(), `SELECT status, source_deployment_id FROM change_requests WHERE id = $1`, done).Scan(&st, &src); err != nil || st != "applied" || src != nil {
		t.Fatalf("applied request after its deployment went: %s %v %v", st, src, err)
	}
}

// Deleting an app, a user, a request or a project is never blocked.
func TestMigration17DeletesAreNotBlocked(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	user := testdb.User(t, f.pool, false)
	src := f.one(`INSERT INTO config_sources (project_id, repo_id, branch, connected_by) VALUES ($1, 100, 'main', $2) RETURNING id`, p, user)
	app := f.app(p, "web")
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{port}' WHERE id = $2`, src, app)
	dep := f.deployment(app)
	d := f.dbID(p, "main")
	f.must(`INSERT INTO database_links (database_id, app_id, project_id, env_key, config_source_id) VALUES ($1, $2, $3, 'DATABASE_URL', $4)`, d, app, p, src)

	mk := func(kind string, srcDep any) uuid.UUID {
		return f.one(`INSERT INTO change_requests (project_id, kind, app_id, source_deployment_id, plan_hash, requested_by) VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`, p, kind, app, srcDep, hash64, user)
	}
	b := mk("build", nil)
	mk("redeploy", dep)
	mk("rollback", dep)
	f.must(`INSERT INTO change_requests (project_id, kind, repo_id, branch, commit_sha, plan_hash, requested_by, decided_by, config_source_id) VALUES ($1, 'push', 100, 'main', $2, $3, $4, $4, $5)`, p, sha1, hash64, user, src)
	f.must(`UPDATE builds SET change_request_id = $1 WHERE app_id = $2`, b, app)
	f.must(`UPDATE deployments SET change_request_id = $1 WHERE id = $2`, b, dep)

	// A request that has produced builds can be deleted: they keep going, unlinked.
	f.must(`DELETE FROM change_requests WHERE id = $1`, b)
	if testdb.Count(t, f.pool, `SELECT 1 FROM builds WHERE app_id = $1 AND change_request_id IS NULL`, app) != 1 ||
		testdb.Count(t, f.pool, `SELECT 1 FROM deployments WHERE id = $1 AND change_request_id IS NULL`, dep) != 1 {
		t.Fatal("builds and deployments should survive their request")
	}
	mk("build", nil)

	// The user: every user column on the new tables is nulled.
	f.must(`DELETE FROM users WHERE id = $1`, user)
	if testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE requested_by IS NOT NULL OR decided_by IS NOT NULL`) != 0 ||
		testdb.Count(t, f.pool, `SELECT 1 FROM config_sources WHERE connected_by IS NOT NULL`) != 0 {
		t.Fatal("user columns should be null")
	}
	if testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE project_id = $1`, p) != 4 {
		t.Fatal("requests should survive their user")
	}

	// The app: its requests go with it, in any cascade order, with a pending
	// redeploy on one of its deployments.
	f.must(`DELETE FROM apps WHERE id = $1`, app)
	if testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE app_id IS NOT NULL`) != 0 {
		t.Fatal("app requests should go with the app")
	}
	if testdb.Count(t, f.pool, `SELECT 1 FROM change_requests WHERE kind = 'push'`) != 1 ||
		testdb.Count(t, f.pool, `SELECT 1 FROM database_links WHERE project_id = $1`, p) != 0 {
		t.Fatal("push request stays, links go with the app")
	}

	// The project, with everything left.
	app2 := f.app(p, "web2")
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{port}' WHERE id = $2`, src, app2)
	dep2 := f.deployment(app2)
	f.must(`INSERT INTO change_requests (project_id, kind, app_id, source_deployment_id, plan_hash) VALUES ($1, 'redeploy', $2, $3, $4)`, p, app2, dep2, hash64)
	f.must(`DELETE FROM databases WHERE project_id = $1`, p) // databases RESTRICT their project, as before
	f.must(`DELETE FROM projects WHERE id = $1`, p)
	for _, tbl := range []string{"change_requests", "config_sources", "apps"} {
		if testdb.Count(t, f.pool, `SELECT 1 FROM `+tbl) != 0 {
			t.Fatalf("%s left behind", tbl)
		}
	}
}

// A repo going away takes its source and push requests with it and blocks nothing new.
func TestMigration17DeleteRepo(t *testing.T) {
	f := newFix17(t)
	p := f.project()
	src := f.source(p, 100)
	r := f.push(p, 100)
	r.source = src
	if err := f.insert(r); err != nil {
		t.Fatal(err)
	}
	f.must(`DELETE FROM github_repos WHERE repo_id = 100`)
	if testdb.Count(t, f.pool, `SELECT 1 FROM config_sources`) != 0 || testdb.Count(t, f.pool, `SELECT 1 FROM change_requests`) != 0 {
		t.Fatal("source and push request should go with the repo")
	}
}

func repoRoot17(t *testing.T) string {
	dir, _ := os.Getwd()
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return dir
		}
		if filepath.Dir(dir) == dir {
			t.Fatal("go.work not found")
		}
		dir = filepath.Dir(dir)
	}
}

// Up, down, up again, with data on the old columns.
func TestMigration17UpDownUp(t *testing.T) {
	f := newFix17(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot17(t), "db", "migrations", "00017_config_and_approvals.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	// Rows that exist before the Down must not stop it.
	p := f.project()
	src := f.source(p, 100)
	app := f.app(p, "web")
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{port}' WHERE id = $2`, src, app)
	dep := f.deployment(app)
	f.must(`INSERT INTO change_requests (project_id, kind, app_id, source_deployment_id, plan_hash) VALUES ($1, 'redeploy', $2, $3, $4)`, p, app, dep, hash64)

	// Later migrations hang tables and columns on change_requests and apps
	// (00020), so they go first, newest first.
	for _, name := range []string{"00021_platform_base_domain.sql", "00020_release_command.sql"} {
		later, err := os.ReadFile(filepath.Join(repoRoot17(t), "db", "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		_, laterDown, _ := strings.Cut(string(later), "-- +goose Down")
		f.must(laterDown)
	}

	f.must(down)
	gone := func(q string) {
		t.Helper()
		if testdb.Count(t, f.pool, q) != 0 {
			t.Fatalf("still there after Down: %s", q)
		}
	}
	gone(`SELECT 1 FROM information_schema.tables WHERE table_name IN ('config_sources', 'change_requests')`)
	gone(`SELECT 1 FROM information_schema.columns WHERE column_name IN ('config_source_id', 'managed_fields', 'change_request_id')`)
	gone(`SELECT 1 FROM pg_proc WHERE proname IN ('change_requests_source_gone', 'apps_clear_managed_fields')`)
	gone(`SELECT 1 FROM pg_constraint WHERE conname = 'deployments_id_app_uk'`)
	// What was there before is untouched.
	if testdb.Count(t, f.pool, `SELECT 1 FROM apps WHERE id = $1`, app) != 1 {
		t.Fatal("app lost")
	}

	f.must(up)
	if testdb.Count(t, f.pool, `SELECT 1 FROM information_schema.tables WHERE table_name IN ('config_sources', 'change_requests')`) != 2 {
		t.Fatal("tables missing after the second Up")
	}
	// The constraints work again.
	refused(t, "unknown field after up again", f.exec(`UPDATE apps SET managed_fields = '{x}' WHERE id = $1`, app), "apps_managed_fields_known")
}
