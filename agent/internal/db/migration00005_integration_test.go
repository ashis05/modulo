//go:build integration

package db_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// These tests pin every refusal migration 00005 promises.

type fix struct {
	t    *testing.T
	pool *pgxpool.Pool
	n    int
}

func newFix(t *testing.T) *fix {
	pool, _ := testdb.New(t)
	testdb.Installation(t, pool, 1, 100, "acme/web")
	return &fix{t: t, pool: pool}
}

func (f *fix) project() uuid.UUID {
	f.n++
	return testdb.Project(f.t, f.pool, fmt.Sprintf("p%d", f.n))
}

func (f *fix) app(project uuid.UUID, slug string) uuid.UUID {
	return testdb.App(f.t, f.pool, project, slug, 100, "main")
}

func (f *fix) exec(q string, args ...any) error {
	_, err := f.pool.Exec(context.Background(), q, args...)
	return err
}

const insDB = `INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb) VALUES ($1, $2, $3, '18', $4, 500, $5)`

func (f *fix) db(project uuid.UUID, slug string, mem, disk int) error {
	return f.exec(insDB, project, slug, "postgres", mem, disk)
}

func (f *fix) dbID(project uuid.UUID, slug string) uuid.UUID {
	if err := f.db(project, slug, 64, 128); err != nil {
		f.t.Fatal(err)
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM databases WHERE project_id=$1 AND slug=$2`, project, slug).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func refused(t *testing.T, what string, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: accepted, want refusal", what)
	}
	if want != "" && !strings.Contains(err.Error(), want) {
		t.Fatalf("%s: got %q, want it to contain %q", what, err, want)
	}
}

func TestMigration5Limits(t *testing.T) {
	f := newFix(t)
	a := f.project()
	for i := 0; i < 4; i++ {
		if err := f.db(a, fmt.Sprintf("d%d", i), 64, 128); err != nil {
			t.Fatal(err)
		}
	}
	refused(t, "5th in project", f.db(a, "d4", 64, 128), "per project")
	b, c := f.project(), f.project()
	for i := 0; i < 4; i++ {
		if err := f.db(b, fmt.Sprintf("d%d", i), 64, 128); err != nil {
			t.Fatal(err)
		}
		if err := f.db(c, fmt.Sprintf("d%d", i), 64, 128); err != nil {
			t.Fatal(err)
		}
	}
	refused(t, "13th on platform", f.db(f.project(), "x", 64, 128), "on this platform")
}

func TestMigration5Budgets(t *testing.T) {
	f := newFix(t)
	a, b := f.project(), f.project()
	for i := 0; i < 4; i++ {
		if err := f.db(a, fmt.Sprintf("d%d", i), 64, 2048); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db(b, "ok", 64, 2048); err != nil { // exactly 10240 MB
		t.Fatal(err)
	}
	refused(t, "disk budget", f.db(b, "over", 64, 128), "disk budget")

	g := newFix(t)
	p := g.project()
	if err := g.db(p, "m1", 2048, 128); err != nil {
		t.Fatal(err)
	}
	if err := g.db(p, "m2", 2048, 128); err != nil { // exactly 4096 MB
		t.Fatal(err)
	}
	refused(t, "memory budget", g.db(p, "m3", 64, 128), "memory budget")
}

func TestMigration5ColumnChecks(t *testing.T) {
	f := newFix(t)
	p := f.project()
	if err := f.db(p, "main", 64, 128); err != nil {
		t.Fatal(err)
	}
	refused(t, "duplicate slug", f.db(p, "main", 64, 128), "databases_project_slug_uk")
	refused(t, "modulo- slug", f.db(p, "modulo-x", 64, 128), "slug_check")
	refused(t, "double dash", f.db(p, "a--b", 64, 128), "slug_check")
	// ready with no secrets
	refused(t, "ready without secrets", f.exec(`UPDATE databases SET status='ready' WHERE project_id=$1`, p), "databases_live_has_secrets")
	// the stored generated names come from the id, never the slug
	var cn, vn string
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id, container_name, volume_name FROM databases WHERE project_id=$1`, p).Scan(&id, &cn, &vn); err != nil {
		t.Fatal(err)
	}
	tail := strings.ReplaceAll(id.String(), "-", "")
	tail = tail[len(tail)-8:]
	if cn != "modulo-db-"+tail || vn != "modulo-dbdata-"+tail {
		t.Fatalf("generated names %q %q", cn, vn)
	}
}

func TestMigration5Links(t *testing.T) {
	f := newFix(t)
	p1, p2 := f.project(), f.project()
	app1, app2 := f.app(p1, "web1"), f.app(p2, "web2")
	db1 := f.dbID(p1, "main")
	const ins = `INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, $4)`

	refused(t, "link across projects", f.exec(ins, db1, app2, p1, "DATABASE_URL"), "violates foreign key")
	refused(t, "link across projects (db side)", f.exec(ins, db1, app2, p2, "DATABASE_URL"), "violates foreign key")
	for _, k := range []string{"PORT", "HOSTNAME", "MODULO_X"} {
		refused(t, "link key "+k, f.exec(ins, db1, app1, p1, k), "env_key_check")
	}
	if err := f.exec(ins, db1, app1, p1, "DATABASE_URL"); err != nil {
		t.Fatal(err)
	}
	// env var named like a link: app level and project level
	const env = `INSERT INTO env_vars (project_id, app_id, key, sealed_value, key_id) VALUES ($1, $2, $3, '\x00', 'k')`
	refused(t, "env var equals link (app)", f.exec(env, p1, app1, "DATABASE_URL"), "set by a linked database")
	refused(t, "env var equals link (project)", f.exec(env, p1, nil, "DATABASE_URL"), "set by a linked database")
	// another app's env var of the same name is fine
	app1b := f.app(p1, "web1b")
	if err := f.exec(env, p1, app1b, "DATABASE_URL"); err != nil {
		t.Fatalf("other app's env var: %v", err)
	}
	// link whose key equals an existing env var
	db2 := f.dbID(p1, "second")
	if err := f.exec(env, p1, app1, "SECOND_URL"); err != nil {
		t.Fatal(err)
	}
	refused(t, "link equals env var (app)", f.exec(ins, db2, app1, p1, "SECOND_URL"), "already exists")
	if err := f.exec(env, p1, nil, "PROJ_URL"); err != nil {
		t.Fatal(err)
	}
	refused(t, "link equals env var (project)", f.exec(ins, db2, app1, p1, "PROJ_URL"), "already exists")
	// deleting a project that has a database
	refused(t, "project delete with database", f.exec(`DELETE FROM projects WHERE id=$1`, p1), "databases_project_id_fkey")
}

// The two triggers must serialise: a link and an env var of the same name
// inserted in concurrent transactions cannot both commit.
func TestMigration5LinkEnvRace(t *testing.T) {
	f := newFix(t)
	p := f.project()
	app := f.app(p, "web")
	dbID := f.dbID(p, "main")
	ctx := context.Background()

	tx1, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback(ctx) //nolint:errcheck
	if _, err := tx1.Exec(ctx, `INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1,$2,$3,'RACE_URL')`, dbID, app, p); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(ctx, `INSERT INTO env_vars (project_id, app_id, key, sealed_value, key_id) VALUES ($1,$2,'RACE_URL','\x00','k')`, p, app)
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
		refused(t, "concurrent env var", err, "set by a linked database")
	case <-time.After(5 * time.Second):
		t.Fatal("env insert never finished")
	}
}

func TestMigration5Requests(t *testing.T) {
	f := newFix(t)
	p := f.project()
	d := f.dbID(p, "main")
	const ins = `INSERT INTO db_requests (project_id, database_id, op, mode, error_code) VALUES ($1, $2, $3, $4, $5)`
	if err := f.exec(ins, p, d, "pg.rows", "read", nil); err != nil {
		t.Fatal(err)
	}
	if err := f.exec(ins, p, d, "pg.exec", "write", "sqlstate:23505"); err != nil {
		t.Fatal(err)
	}
	refused(t, "read mode with pg.exec", f.exec(ins, p, d, "pg.exec", "read", nil), "db_requests_mode_matches_op")
	refused(t, "error_code with spaces", f.exec(ins, p, d, "pg.rows", "read", "relation x does not exist"), "error_code_check")
}

func TestMigration5Desktop(t *testing.T) {
	f := newFix(t)
	p := f.project()
	d := f.dbID(p, "main")
	u := testdb.User(f.t, f.pool, false)
	role := "ix_" + strings.ReplaceAll(u.String(), "-", "")[20:]
	if len(role) != 15 {
		t.Fatalf("role %q", role)
	}
	const login = `INSERT INTO db_logins (database_id, project_id, user_id, access, role_name, status, sealed_verifier) VALUES ($1,$2,$3,'read',$4,$5,$6)`
	if err := f.exec(login, d, p, u, role, "ready", []byte{1}); err != nil {
		t.Fatal(err)
	}
	refused(t, "second live login", f.exec(login, d, p, u, role, "pending", []byte{1}), "db_logins_live_uk")
	refused(t, "live login without verifier", f.exec(login, d, p, testdb.User(f.t, f.pool, false), "ix_0123456789ab", "ready", nil), "db_logins_verifier")
	refused(t, "revoked login with verifier", f.exec(login, d, p, testdb.User(f.t, f.pool, false), "ix_0123456789ab", "revoked", []byte{1}), "db_logins_verifier")
	if err := f.exec(login, d, p, testdb.User(f.t, f.pool, false), "ix_0123456789ab", "revoked", nil); err != nil {
		t.Fatal(err)
	}
	refused(t, "bad role name", f.exec(login, d, p, testdb.User(f.t, f.pool, false), "ix_ABC", "ready", []byte{1}), "role_name_check")

	var lid uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM db_logins WHERE user_id=$1`, u).Scan(&lid); err != nil {
		t.Fatal(err)
	}
	const win = `INSERT INTO db_access_windows (login_id, database_id, status, created_at, expires_at) VALUES ($1,$2,'open', now(), now() + $3::interval)`
	if err := f.exec(win, lid, d, "1 hour"); err != nil {
		t.Fatal(err)
	}
	refused(t, "second open window", f.exec(win, lid, d, "1 hour"), "db_access_windows_live_uk")
	if err := f.exec(`UPDATE db_access_windows SET status='closed'`); err != nil {
		t.Fatal(err)
	}
	refused(t, "25 hour window", f.exec(win, lid, d, "25 hours"), "max_24h")

	// an app slug dbg-x; gateway label format
	refused(t, "app slug dbg-x", f.exec(`INSERT INTO apps (project_id, slug, name, repo_id, production_branch) VALUES ($1, 'dbg-x', 'x', 100, 'main')`, p), "apps_slug_not_gateway")
	refused(t, "bad gateway label", f.exec(`UPDATE databases SET gateway_label='dbg-xyz'`), "gateway_label_fmt")
}
