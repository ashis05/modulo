//go:build integration

package db_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

// Migration 00024: crates. One test per CHECK and trigger, then up,
// down, up again with data.

type fix24 struct{ *fix17 }

func newFix24(t *testing.T) *fix24 { return &fix24{newFix17(t)} }

const insCrate = `INSERT INTO buckets (project_id, slug, quota_mb) VALUES ($1, $2, $3)`

func (f *fix24) crate(project uuid.UUID, slug string, quota int) error {
	return f.exec(insCrate, project, slug, quota)
}

func (f *fix24) crateID(project uuid.UUID, slug string) uuid.UUID {
	f.t.Helper()
	return f.one(`INSERT INTO buckets (project_id, slug, quota_mb) VALUES ($1, $2, 100) RETURNING id`, project, slug)
}

const insLink = `INSERT INTO bucket_links (bucket_id, app_id, project_id, env_prefix) VALUES ($1, $2, $3, $4)`

func TestMigration24CrateColumns(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	for _, s := range []string{"uploads", "a", "a-b", strings.Repeat("a", 30)} {
		if err := f.crate(p, s, 100); err != nil {
			t.Fatalf("slug %q: %v", s, err)
		}
		f.must(`DELETE FROM buckets WHERE project_id = $1`, p)
	}
	for _, s := range []string{"", "1a", "A", "a-", "-a", "a--b", "a_b", "modulo-x", strings.Repeat("a", 31)} {
		refused(t, "slug "+s, f.crate(p, s, 100), "buckets_slug_check")
	}
	for _, q := range []int{99, 10241, 0, -1} {
		refused(t, fmt.Sprint("quota ", q), f.crate(p, "q", q), "buckets_quota_mb_check")
	}
	f.must(insCrate, p, "lo", 100)
	f.must(insCrate, p, "hi", 10240)
	refused(t, "duplicate slug", f.crate(p, "lo", 100), "buckets_project_slug_uk")
	// The same slug in another project is fine.
	if err := f.crate(f.project(), "lo", 100); err != nil {
		t.Fatal(err)
	}
	id := f.one(`SELECT id FROM buckets WHERE project_id = $1 AND slug = 'lo'`, p)
	// The Garage name is the slug and the last 8 hex digits of the id.
	want := "lo-" + strings.ReplaceAll(id.String(), "-", "")[24:]
	if n := testdb.Count(t, f.pool, `SELECT 1 FROM buckets WHERE id = $1 AND s3_name = $2`, id, want); n != 1 {
		t.Fatalf("s3_name is not slug-<8 hex of the id>")
	}
	set := func(col string, v any) error {
		return f.exec(`UPDATE buckets SET `+col+` = $1 WHERE id = $2`, v, id)
	}
	for col, bad := range map[string]any{
		"status": "gone", "created_via": "api", "max_objects": 1000001, "bytes_used": -1, "objects_used": -1, "unfinished_bytes": -1,
	} {
		refused(t, col, set(col, bad), "buckets_"+col+"_check")
	}
	f.must(`UPDATE buckets SET max_objects = 1000000, bytes_used = 0, objects_used = 0, unfinished_bytes = 0 WHERE id = $1`, id)
	refused(t, "max_objects 0", set("max_objects", 0), "buckets_max_objects_check")
	refused(t, "s3_name is generated", set("s3_name", "x"), "")
	// A project with a crate cannot be deleted.
	refused(t, "project delete with crate", f.exec(`DELETE FROM projects WHERE id = $1`, p), "buckets_project_id_fkey")
}

func TestMigration24ReadyNeedsSecrets(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	id := f.crateID(p, "docs")
	refused(t, "ready without a key", f.exec(`UPDATE buckets SET status = 'ready' WHERE id = $1`, id), "buckets_ready_has_secrets")
	refused(t, "ready with half a key", f.exec(`UPDATE buckets SET status = 'ready', sealed_browse_secret = '\x01', key_id = 'k' WHERE id = $1`, id), "buckets_ready_has_secrets")
	refused(t, "ready without the sealed secret", f.exec(`UPDATE buckets SET status = 'ready', key_id = 'k', garage_key_id = 'GK0' WHERE id = $1`, id), "buckets_ready_has_secrets")
	f.must(`UPDATE buckets SET status = 'ready', sealed_browse_secret = '\x01', key_id = 'k', garage_key_id = 'GK0' WHERE id = $1`, id)
	// creating, error and deleting need no secrets (a failed create can happen before sealing).
	for _, s := range []string{"error", "deleting", "creating"} {
		f.must(`UPDATE buckets SET status = $1, sealed_browse_secret = NULL, key_id = NULL, garage_key_id = NULL WHERE id = $2`, s, id)
	}
}

func TestMigration24ProjectAndPlatformCaps(t *testing.T) {
	f := newFix24(t)
	a, b, c := f.project(), f.project(), f.project()
	for i := 0; i < 5; i++ {
		if err := f.crate(a, fmt.Sprintf("c%d", i), 100); err != nil {
			t.Fatal(err)
		}
	}
	refused(t, "sixth in a project", f.crate(a, "c5", 100), "crate limit per project")
	for i := 0; i < 5; i++ {
		if err := f.crate(b, fmt.Sprintf("c%d", i), 100); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := f.crate(c, fmt.Sprintf("c%d", i), 100); err != nil {
			t.Fatal(err)
		}
	}
	// 12 on the platform. A 'deleting' row still counts.
	f.must(`UPDATE buckets SET status = 'deleting' WHERE project_id = $1 AND slug = 'c0'`, c)
	refused(t, "13th on the platform", f.crate(c, "c2", 100), "crate limit on this platform")
}

func TestMigration24QuotaBudget(t *testing.T) {
	f := newFix24(t)
	a, b, c := f.project(), f.project(), f.project()
	// 25600 MB is the budget: 10240 + 10240 + 5120.
	for _, c := range []struct {
		p    uuid.UUID
		slug string
		q    int
	}{{a, "x", 10240}, {a, "y", 10240}, {b, "z", 5120}} {
		if err := f.crate(c.p, c.slug, c.q); err != nil {
			t.Fatal(err)
		}
	}
	refused(t, "over the budget by 100", f.crate(c, "w", 100), "crate storage budget exhausted")
	// Free some and it fits.
	f.must(`UPDATE buckets SET quota_mb = 5120 WHERE project_id = $1 AND slug = 'y'`, a)
	f.must(insCrate, c, "w", 5120)
	// Quota update over the budget is refused; a decrease and an equal value are fine.
	refused(t, "raise over the budget", f.exec(`UPDATE buckets SET quota_mb = 5121 WHERE project_id = $1 AND slug = 'w'`, c), "crate storage budget exhausted")
	f.must(`UPDATE buckets SET quota_mb = 5120 WHERE project_id = $1 AND slug = 'w'`, c)
	f.must(`UPDATE buckets SET quota_mb = 200 WHERE project_id = $1 AND slug = 'w'`, c)
	f.must(`UPDATE buckets SET quota_mb = 5120 WHERE project_id = $1 AND slug = 'w'`, c)
	// A 'deleting' row still owns its quota.
	f.must(`UPDATE buckets SET status = 'deleting' WHERE project_id = $1 AND slug = 'x'`, a)
	refused(t, "deleting row still counts", f.exec(`UPDATE buckets SET quota_mb = 5121 WHERE project_id = $1 AND slug = 'w'`, c), "crate storage budget exhausted")
}

func TestMigration24LinkColumns(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	app := f.app(p, "web")
	cr := f.crateID(p, "up")
	for _, bad := range []string{"s3_", "S3", "_S3_", "3S_", "MODULO_X_", "A" + strings.Repeat("B", 25) + "_", "S3-", ""} {
		refused(t, "prefix "+bad, f.exec(insLink, cr, app, p, bad), "bucket_links_env_prefix_check")
	}
	// The default prefix when none is given.
	f.must(`INSERT INTO bucket_links (bucket_id, app_id, project_id) VALUES ($1, $2, $3)`, cr, app, p)
	if testdb.Count(t, f.pool, `SELECT 1 FROM bucket_links WHERE app_id = $1 AND env_prefix = 'S3_' AND status = 'pending'`, app) != 1 {
		t.Fatal("default prefix or status wrong")
	}
	refused(t, "same crate twice on an app", f.exec(insLink, cr, app, p, "OTHER_"), "bucket_links_app_bucket_uk")
	cr2 := f.crateID(p, "exports")
	refused(t, "prefix reuse on one app", f.exec(insLink, cr2, app, p, "S3_"), "bucket_links_app_prefix_uk")
	f.must(insLink, cr2, app, p, "EXPORTS_S3_")
	// The same prefix on another app is fine.
	app2 := f.app(p, "worker")
	f.must(insLink, cr, app2, p, "S3_")
	// status and ready-has-secrets.
	l := f.one(`SELECT id FROM bucket_links WHERE app_id = $1 AND env_prefix = 'S3_'`, app)
	refused(t, "link status", f.exec(`UPDATE bucket_links SET status = 'gone' WHERE id = $1`, l), "bucket_links_status_check")
	refused(t, "ready link without a key", f.exec(`UPDATE bucket_links SET status = 'ready' WHERE id = $1`, l), "bucket_links_ready_has_secrets")
	refused(t, "ready link without the sealed secret", f.exec(`UPDATE bucket_links SET status = 'ready', garage_key_id = 'GK1', key_id = 'k' WHERE id = $1`, l), "bucket_links_ready_has_secrets")
	f.must(`UPDATE bucket_links SET status = 'ready', garage_key_id = 'GK1', sealed_secret = '\x01', key_id = 'k' WHERE id = $1`, l)
	for _, s := range []string{"revoking", "failed", "pending"} {
		f.must(`UPDATE bucket_links SET status = $1 WHERE id = $2`, s, l)
	}
}

func TestMigration24LinkSameProject(t *testing.T) {
	f := newFix24(t)
	p1, p2 := f.project(), f.project()
	app1, app2 := f.app(p1, "web1"), f.app(p2, "web2")
	cr := f.crateID(p1, "up")
	refused(t, "link across projects", f.exec(insLink, cr, app2, p1, "S3_"), "violates foreign key")
	refused(t, "link across projects (crate side)", f.exec(insLink, cr, app2, p2, "S3_"), "violates foreign key")
	refused(t, "link across projects (app side)", f.exec(insLink, cr, app1, p2, "S3_"), "violates foreign key")
	f.must(insLink, cr, app1, p1, "S3_")
	// Deleting the app cascades the link; the crate stays.
	f.must(`DELETE FROM apps WHERE id = $1`, app1)
	if testdb.Count(t, f.pool, `SELECT 1 FROM bucket_links`) != 0 || testdb.Count(t, f.pool, `SELECT 1 FROM buckets WHERE id = $1`, cr) != 1 {
		t.Fatal("deleting an app must drop its links and keep the crate")
	}
}

func TestMigration24LinkCapPerProject(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	var crates []uuid.UUID
	for i := 0; i < 5; i++ {
		crates = append(crates, f.crateID(p, fmt.Sprintf("c%d", i)))
	}
	var apps []uuid.UUID
	for i := 0; i < 5; i++ {
		apps = append(apps, f.app(p, fmt.Sprintf("a%d", i)))
	}
	n := 0
	for _, a := range apps[:4] {
		for i, c := range crates {
			f.must(insLink, c, a, p, fmt.Sprintf("C%d_", i))
			n++
		}
	}
	if n != 20 {
		t.Fatal("setup")
	}
	refused(t, "21st link in a project", f.exec(insLink, crates[0], apps[4], p, "C0_"), "crate link limit per project")
}

func TestMigration24EnvClash(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	app, other := f.app(p, "web"), f.app(p, "other")
	cr := f.crateID(p, "up")
	const env = `INSERT INTO env_vars (project_id, app_id, key, sealed_value, key_id) VALUES ($1, $2, $3, '\x00', 'k')`
	const dblink = `INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, $4)`

	// A link whose six names meet an existing env var: each of the six, app level and project level.
	for i, suffix := range []string{"ENDPOINT", "REGION", "BUCKET", "ACCESS_KEY_ID", "SECRET_ACCESS_KEY", "FORCE_PATH_STYLE"} {
		key := "S3_" + suffix
		scope := any(app)
		if i%2 == 1 {
			scope = nil // project level reaches every app
		}
		f.must(env, p, scope, key)
		refused(t, "link vs env var "+key, f.exec(insLink, cr, app, p, "S3_"), "already exists")
		f.must(`DELETE FROM env_vars WHERE project_id = $1 AND key = $2`, p, key)
	}
	// Another app's env var does not matter.
	f.must(env, p, other, "S3_ENDPOINT")
	f.must(insLink, cr, app, p, "S3_")
	// An env var named like a name a link creates: app level and project level.
	refused(t, "env var equals link name (app)", f.exec(env, p, app, "S3_SECRET_ACCESS_KEY"), "set by a linked crate")
	refused(t, "env var equals link name (project)", f.exec(env, p, nil, "S3_BUCKET"), "set by a linked crate")
	// A different app's env var of that name is fine, and so is a name that only looks alike.
	f.must(env, p, other, "S3_BUCKET")
	f.must(env, p, app, "S3_BUCKETS")
	f.must(env, p, nil, "S3_REGIONS")
	// Moving an env var onto the link's name is refused too.
	f.must(env, p, app, "SOMETHING")
	refused(t, "env var renamed onto a link name", f.exec(`UPDATE env_vars SET key = 'S3_REGION' WHERE project_id = $1 AND key = 'SOMETHING'`, p), "set by a linked crate")

	// Against a database link, both directions.
	db := f.dbID(p, "main")
	f.must(dblink, db, other, p, "UP_S3_ENDPOINT")
	refused(t, "link vs database link", f.exec(insLink, cr, other, p, "UP_S3_"), "already exists")
	f.must(dblink, db, app, p, "DATABASE_URL")
	f.must(insLink, cr, other, p, "OTHER_S3_")
	refused(t, "database link vs crate link", f.exec(dblink, f.dbID(p, "second"), other, p, "OTHER_S3_REGION"), "already exists")
	// A database link of another app with the same name is fine.
	f.must(dblink, f.dbID(p, "fourth"), app, p, "OTHER_S3_REGION")
	// And a database link whose name only looks alike.
	f.must(dblink, f.dbID(p, "third"), other, p, "OTHER_S3_REGIONS")
	// Moving a database link onto a crate name is refused.
	refused(t, "database link renamed onto a crate name", f.exec(`UPDATE database_links SET env_key = 'OTHER_S3_BUCKET' WHERE app_id = $1 AND env_key = 'OTHER_S3_REGIONS'`, other), "already exists")
	// The 00005 refusals still hold.
	refused(t, "env var equals database link", f.exec(env, p, other, "UP_S3_ENDPOINT"), "set by a linked database")
}

// A crate link and an env var of the same name inserted in concurrent transactions
// cannot both commit.
func TestMigration24LinkEnvRace(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	app := f.app(p, "web")
	cr := f.crateID(p, "up")
	ctx := context.Background()

	tx1, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback(ctx) //nolint:errcheck
	if _, err := tx1.Exec(ctx, insLink, cr, app, p, "RACE_"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(ctx, `INSERT INTO env_vars (project_id, app_id, key, sealed_value, key_id) VALUES ($1,$2,'RACE_BUCKET','\x00','k')`, p, app)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("env insert did not wait for the link transaction (err=%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := tx1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		refused(t, "concurrent env var", err, "set by a linked crate")
	case <-time.After(5 * time.Second):
		t.Fatal("env insert never finished")
	}
}

// Concurrent inserts cannot slip past the project cap.
func TestMigration24CapRace(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	for i := 0; i < 4; i++ {
		f.must(insCrate, p, fmt.Sprintf("c%d", i), 100)
	}
	ctx := context.Background()
	res := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func(i int) {
			_, err := f.pool.Exec(ctx, insCrate, p, fmt.Sprintf("r%d", i), 100)
			res <- err
		}(i)
	}
	ok := 0
	for i := 0; i < 2; i++ {
		if <-res == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("%d of 2 concurrent inserts passed the cap, want exactly 1", ok)
	}
}

func TestMigration24Requests(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	cr := f.crateID(p, "up")
	const ins = `INSERT INTO crate_requests (project_id, bucket_id, op, mode) VALUES ($1, $2, $3, $4)`
	for _, op := range []string{"list", "head", "search", "download", "preview"} {
		f.must(ins, p, cr, op, "read")
		refused(t, op+" as write", f.exec(ins, p, cr, op, "write"), "crate_requests_mode_matches_op")
	}
	for _, op := range []string{"mkdir", "delete", "upload", "upload_part", "upload_begin", "upload_complete", "upload_abort"} {
		f.must(ins, p, cr, op, "write")
		refused(t, op+" as read", f.exec(ins, p, cr, op, "read"), "crate_requests_mode_matches_op")
	}
	refused(t, "unknown op", f.exec(ins, p, cr, "rename", "write"), "crate_requests_")
	refused(t, "unknown mode", f.exec(ins, p, cr, "list", "admin"), "crate_requests_mode_check")
	refused(t, "request for another project's crate", f.exec(ins, f.project(), cr, "list", "read"), "violates foreign key")
	id := f.one(ins+` RETURNING id`, p, cr, "list", "read")
	refused(t, "status", f.exec(`UPDATE crate_requests SET status = 'weird' WHERE id = $1`, id), "crate_requests_status_check")
	for _, code := range []string{"quota_exceeded", "garage_unavailable", "not_ready", "too_large", "bad_key"} {
		f.must(`UPDATE crate_requests SET error_code = $1 WHERE id = $2`, code, id)
	}
	for _, code := range []string{"Quota", "a", "quota exceeded", "sqlstate:23505", strings.Repeat("a", 25), "x\ny"} {
		refused(t, "code "+code, f.exec(`UPDATE crate_requests SET error_code = $1 WHERE id = $2`, code, id), "crate_requests_error_code_check")
	}
	f.must(`INSERT INTO crate_results (request_id, sealed_body, expires_at) VALUES ($1, '\x01', now() + interval '2 minutes')`, id)
	refused(t, "second result", f.exec(`INSERT INTO crate_results (request_id, sealed_body, expires_at) VALUES ($1, '\x01', now())`, id), "crate_results_pkey")
	// Deleting the crate row takes its requests and results with it.
	f.must(`DELETE FROM buckets WHERE id = $1`, cr)
	if testdb.Count(t, f.pool, `SELECT 1 FROM crate_requests`) != 0 || testdb.Count(t, f.pool, `SELECT 1 FROM crate_results`) != 0 {
		t.Fatal("requests and results must go with the crate")
	}
}

func TestMigration24ReservedSlugAndManagedFields(t *testing.T) {
	f := newFix24(t)
	p := f.project()
	for _, s := range []string{"s3", "modulo", "edge", "www", "api"} {
		refused(t, "app "+s, f.exec(`INSERT INTO apps (project_id, slug, name, repo_id, production_branch) VALUES ($1, $2, $2, 100, 'main')`, p, s), "apps_slug_check")
	}
	f.app(p, "s3x")
	f.app(p, "my-s3")
	app := f.app(p, "web")
	src := f.source(p, 100)
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{root,port,health,health_timeout,memory,cpu,read_only,databases,release,release_timeout,rollback,crates}' WHERE id = $2`, src, app)
	refused(t, "unknown field", f.exec(`UPDATE apps SET managed_fields = '{crates,buckets}' WHERE id = $1`, app), "apps_managed_fields_known")
}

func TestMigration24UpDownUp(t *testing.T) {
	f := newFix24(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot17(t), "db", "migrations", "00024_crates.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	up = strings.TrimPrefix(up, "-- +goose Up")
	// Data on every table, including an app that owns the crates key.
	p := f.project()
	app := f.app(p, "web")
	src := f.source(p, 100)
	f.must(`UPDATE apps SET config_source_id = $1, managed_fields = '{port,crates}' WHERE id = $2`, src, app)
	cr := f.crateID(p, "up")
	f.must(insLink, cr, app, p, "S3_")
	f.must(`INSERT INTO crate_requests (project_id, bucket_id, op, mode) VALUES ($1, $2, 'list', 'read')`, p, cr)

	f.must(down)
	gone := func(q string) {
		t.Helper()
		if testdb.Count(t, f.pool, q) != 0 {
			t.Fatalf("still there after Down: %s", q)
		}
	}
	gone(`SELECT 1 FROM information_schema.tables WHERE table_name IN ('buckets', 'bucket_links', 'crate_requests', 'crate_results')`)
	gone(`SELECT 1 FROM pg_proc WHERE proname IN ('buckets_limits', 'buckets_quota_budget', 'bucket_links_limits', 'bucket_links_vs_env', 'env_vars_vs_bucket_links')`)
	// The file-owned crates key is freed and the rest stays.
	if testdb.Count(t, f.pool, `SELECT 1 FROM apps WHERE id = $1 AND managed_fields = '{port}'`, app) != 1 {
		t.Fatal("crates was not taken out of managed_fields")
	}
	refused(t, "crates after Down", f.exec(`UPDATE apps SET managed_fields = '{crates}' WHERE id = $1`, app), "apps_managed_fields_known")
	f.must(`INSERT INTO apps (project_id, slug, name, repo_id, production_branch) VALUES ($1, 's3', 's3', 100, 'main')`, p) // allowed again
	f.must(`DELETE FROM apps WHERE slug = 's3'`)
	// 00005's database link trigger works again, without the crate check.
	f.must(`INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, 'S3_BUCKET')`, f.dbID(p, "main"), app, p)
	f.must(`DELETE FROM database_links`)

	f.must(up)
	if testdb.Count(t, f.pool, `SELECT 1 FROM information_schema.tables WHERE table_name IN ('buckets', 'bucket_links', 'crate_requests', 'crate_results')`) != 4 {
		t.Fatal("tables missing after the second Up")
	}
	cr2 := f.crateID(p, "again")
	f.must(insLink, cr2, app, p, "S3_")
	refused(t, "s3 app after up again", f.exec(`INSERT INTO apps (project_id, slug, name, repo_id, production_branch) VALUES ($1, 's3', 's3', 100, 'main')`, p), "apps_slug_check")
	refused(t, "limits after up again", f.exec(`INSERT INTO buckets (project_id, slug, quota_mb) VALUES ($1, 'big', 99999)`, p), "")
}
