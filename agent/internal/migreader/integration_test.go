//go:build integration

package migreader

import (
	"context"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// pgRun plays the helper: one constant statement in a read-only transaction, text results.
func pgRun(t *testing.T, pool *pgxpool.Pool, seen *[]string) RunFunc {
	return func(ctx context.Context, sql string) (*contracts.DbResultBody, error) {
		*seen = append(*seen, sql)
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return nil, err
		}
		defer conn.Release()
		tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
		if err != nil {
			return nil, err
		}
		defer tx.Rollback(ctx)
		rows, err := tx.Query(ctx, sql, pgx.QueryExecModeSimpleProtocol)
		if err != nil {
			return &contracts.DbResultBody{Error: &contracts.DbError{Message: "x"}}, nil
		}
		defer rows.Close()
		body := &contracts.DbResultBody{}
		for rows.Next() {
			var cells []contracts.DbCell
			for _, raw := range rows.RawValues() {
				if raw == nil {
					cells = append(cells, contracts.DbCell{})
					continue
				}
				s := string(raw)
				cells = append(cells, contracts.DbCell{V: &s})
			}
			body.Rows = append(body.Rows, cells)
		}
		if rows.Err() != nil {
			return &contracts.DbResultBody{Error: &contracts.DbError{Message: "x"}}, nil
		}
		return body, nil
	}
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// clean removes any table of the known names the migrated test database already has.
func clean(t *testing.T, pool *pgxpool.Pool) {
	for _, q := range []string{
		`DROP TABLE IF EXISTS public._prisma_migrations, public.knex_migrations, public.goose_db_version, public.django_migrations,
		   public.schema_migrations, public."SequelizeMeta", public.migrations, public.alembic_version CASCADE`,
		`DROP SCHEMA IF EXISTS drizzle CASCADE`,
	} {
		exec(t, pool, q)
	}
}

func byTool(r contracts.MigrationsApplied, tool string) []contracts.AppliedMigration {
	var out []contracts.AppliedMigration
	for _, m := range r.Migrations {
		if m.Tool == tool {
			out = append(out, m)
		}
	}
	return out
}

func TestAllNineTools(t *testing.T) {
	pool, _ := testdb.New(t)
	clean(t, pool)
	exec(t, pool, `
CREATE TABLE _prisma_migrations (id text PRIMARY KEY, checksum text, finished_at timestamptz, migration_name text, logs text, rolled_back_at timestamptz, started_at timestamptz NOT NULL DEFAULT now(), applied_steps_count int NOT NULL DEFAULT 0);
INSERT INTO _prisma_migrations (id, migration_name, finished_at, started_at) VALUES
  ('1','20240101_init','2024-01-01 10:00:00+00','2024-01-01 10:00:00+00'),
  ('2','20240102_rolled','2024-01-02 10:00:00+00','2024-01-02 10:00:00+00'),
  ('3','20240103_failed',NULL,'2024-01-03 10:00:00+00');
UPDATE _prisma_migrations SET rolled_back_at = now() WHERE id = '2';
CREATE SCHEMA drizzle;
CREATE TABLE drizzle.__drizzle_migrations (id serial PRIMARY KEY, hash text NOT NULL, created_at bigint);
INSERT INTO drizzle.__drizzle_migrations (hash, created_at) VALUES ('abc123', 1700000000000), ('def456', 1700000100000);
CREATE TABLE knex_migrations (id serial PRIMARY KEY, name varchar(255), batch int, migration_time timestamptz);
INSERT INTO knex_migrations (name, batch, migration_time) VALUES ('001_users.js', 1, '2024-02-01 00:00:00+00'), ('002_posts.js', 2, '2024-02-02 00:00:00+00');
CREATE TABLE goose_db_version (id serial PRIMARY KEY, version_id bigint NOT NULL, is_applied boolean NOT NULL, tstamp timestamp DEFAULT now());
INSERT INTO goose_db_version (version_id, is_applied, tstamp) VALUES (0, true, '2024-03-01'), (1, true, '2024-03-02 12:00:00'), (2, true, '2024-03-03'), (2, false, '2024-03-04');
CREATE TABLE django_migrations (id bigserial PRIMARY KEY, app varchar(255), name varchar(255), applied timestamptz);
INSERT INTO django_migrations (app, name, applied) VALUES ('auth','0001_initial','2024-04-01 00:00:00+00'), ('blog','0001_initial','2024-04-02 00:00:00+00');
CREATE TABLE schema_migrations (version varchar PRIMARY KEY);
INSERT INTO schema_migrations VALUES ('20240501000000'), ('20240502000000');
CREATE TABLE "SequelizeMeta" (name varchar(255) PRIMARY KEY);
INSERT INTO "SequelizeMeta" VALUES ('20240601-create-users.js'), ('20240602-add-email.js');
CREATE TABLE migrations (id serial PRIMARY KEY, "timestamp" bigint NOT NULL, name varchar NOT NULL);
INSERT INTO migrations ("timestamp", name) VALUES (1700000000000, 'Init1700000000000'), (1700000200000, 'AddUsers1700000200000');
CREATE TABLE alembic_version (version_num varchar(32) PRIMARY KEY);
INSERT INTO alembic_version VALUES ('ae1027a6acf');
`)
	var seen []string
	res, err := Read(context.Background(), pgRun(t, pool, &seen))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Recognized || len(res.Tools) != 9 || len(res.Unreadable) != 0 || res.Truncated {
		t.Fatalf("%+v", res)
	}
	if len(seen) != 10 {
		t.Fatalf("statements: %d", len(seen))
	}
	want := map[string]int{"prisma": 2, "drizzle": 2, "knex": 2, "goose": 2, "django": 2, "rails": 2, "sequelize": 2, "typeorm": 2, "alembic": 1}
	for tool, n := range want {
		if got := len(byTool(res, tool)); got != n {
			t.Errorf("%s: %d rows, want %d", tool, got, n)
		}
	}
	p := byTool(res, "prisma")
	if p[0].Name != "20240103_failed" || p[0].AppliedAt != nil || p[1].Name != "20240101_init" || *p[1].AppliedAt != "2024-01-01T10:00:00Z" {
		t.Errorf("prisma %+v", p)
	}
	d := byTool(res, "drizzle")
	if d[0].Name != "def456" || *d[0].AppliedAt != "2023-11-14T22:15:00Z" {
		t.Errorf("drizzle %+v", d)
	}
	if k := byTool(res, "knex"); k[0].Name != "002_posts.js" || *k[0].Batch != 2 || *k[0].AppliedAt != "2024-02-02T00:00:00Z" {
		t.Errorf("knex %+v", k)
	}
	if g := byTool(res, "goose"); g[0].Name != "2" || g[1].Name != "1" || g[1].AppliedAt == nil || *g[1].AppliedAt != "2024-03-02T12:00:00Z" {
		t.Errorf("goose %+v", g)
	}
	if dj := byTool(res, "django"); dj[0].Name != "blog.0001_initial" {
		t.Errorf("django %+v", dj)
	}
	if r := byTool(res, "rails"); r[0].Name != "20240502000000" || r[0].AppliedAt != nil {
		t.Errorf("rails %+v", r)
	}
	if s := byTool(res, "sequelize"); s[0].Name != "20240602-add-email.js" {
		t.Errorf("sequelize %+v", s)
	}
	if ty := byTool(res, "typeorm"); ty[0].Name != "AddUsers1700000200000" || *ty[0].AppliedAt != "2023-11-14T22:16:40Z" {
		t.Errorf("typeorm %+v", ty)
	}
	if a := byTool(res, "alembic"); a[0].Name != "ae1027a6acf" {
		t.Errorf("alembic %+v", a)
	}
}

func TestNoToolIsNotRecognized(t *testing.T) {
	pool, _ := testdb.New(t)
	clean(t, pool)
	var seen []string
	res, err := Read(context.Background(), pgRun(t, pool, &seen))
	if err != nil || res.Recognized || len(res.Migrations) != 0 || len(seen) != 1 {
		t.Fatalf("%+v %v seen=%d", res, err, len(seen))
	}
}

func TestTwoToolsAtOnce(t *testing.T) {
	pool, _ := testdb.New(t)
	clean(t, pool)
	exec(t, pool, `CREATE TABLE schema_migrations (version varchar PRIMARY KEY); INSERT INTO schema_migrations VALUES ('1');
CREATE TABLE alembic_version (version_num varchar(32)); INSERT INTO alembic_version VALUES ('a');`)
	var seen []string
	res, err := Read(context.Background(), pgRun(t, pool, &seen))
	if err != nil || len(res.Tools) != 2 || res.Tools[0] != "rails" || res.Tools[1] != "alembic" || len(res.Migrations) != 2 || len(seen) != 3 {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestHostileNamesAndMaliciousTables(t *testing.T) {
	pool, _ := testdb.New(t)
	clean(t, pool)
	exec(t, pool, `CREATE TABLE knex_migrations (id serial PRIMARY KEY, name text, batch int, migration_time timestamptz)`)
	long := strings.Repeat("é", 5000)
	exec(t, pool, `INSERT INTO knex_migrations (name, batch, migration_time) VALUES
	  (E'evil\r\nname\x1b[2J; DROP TABLE users;--', 1, now()),
	  ('`+long+`', 2, now())`)
	// Tables whose names merely look like known ones, or carry SQL: never read.
	exec(t, pool, `CREATE TABLE "migrations; DROP TABLE knex_migrations" (name text)`)
	exec(t, pool, `CREATE TABLE "Knex_Migrations" (name text)`)
	exec(t, pool, `CREATE TABLE "_prisma_migrations'--" (migration_name text)`)
	exec(t, pool, `CREATE SCHEMA "drizzle; x"; CREATE TABLE "drizzle; x".__drizzle_migrations (hash text, created_at bigint)`)
	exec(t, pool, `CREATE TABLE public.alembic_version_x (version_num text)`)
	var seen []string
	res, err := Read(context.Background(), pgRun(t, pool, &seen))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != 1 || res.Tools[0] != "knex" || len(seen) != 2 {
		t.Fatalf("tools %v, %d statements", res.Tools, len(seen))
	}
	known := map[string]bool{DiscoverSQL: true}
	for _, tl := range Tools {
		known[tl.SQL] = true
	}
	for _, q := range seen {
		if !known[q] {
			t.Fatalf("a statement that is not a constant ran: %q", q)
		}
	}
	for _, m := range res.Migrations {
		if len([]rune(m.Name)) > contracts.MigrationNameMax || strings.ContainsAny(m.Name, "\r\n\x1b") {
			t.Fatalf("name not cleaned: %q", m.Name)
		}
	}
	// The hostile row was read as data and the table is still there.
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM knex_migrations`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("knex_migrations: %d %v", n, err)
	}
}

func TestMoreThan200RowsIsCapped(t *testing.T) {
	pool, _ := testdb.New(t)
	clean(t, pool)
	exec(t, pool, `CREATE TABLE schema_migrations (version varchar PRIMARY KEY); INSERT INTO schema_migrations SELECT g::text FROM generate_series(1, 300) g`)
	var seen []string
	res, err := Read(context.Background(), pgRun(t, pool, &seen))
	if err != nil || len(res.Migrations) != 200 || !res.Truncated {
		t.Fatalf("%d %v %v", len(res.Migrations), res.Truncated, err)
	}
}

func TestUnreadableTableIsReportedNotFatal(t *testing.T) {
	pool, _ := testdb.New(t)
	clean(t, pool)
	// Same name as TypeORM's table, other shape.
	exec(t, pool, `CREATE TABLE migrations (foo int); CREATE TABLE schema_migrations (version varchar); INSERT INTO schema_migrations VALUES ('1')`)
	var seen []string
	res, err := Read(context.Background(), pgRun(t, pool, &seen))
	if err != nil || len(res.Unreadable) != 1 || res.Unreadable[0] != "typeorm" || len(res.Migrations) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}
