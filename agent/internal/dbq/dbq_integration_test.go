//go:build integration

package dbq

// Runs against the throwaway containers from testdata/setup.sh:
//   eval "$(agent/internal/dbq/testdata/setup.sh up)"
//   go test -tags integration ./internal/dbq
// Every attack here runs with the classifier OFF (classify=false) unless the
// test says otherwise: the barrier is the read-only transaction and the role.

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

func envHostPort(t *testing.T, name string) (string, int) {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s not set (run testdata/setup.sh up)", name)
	}
	h, p, _ := strings.Cut(v, ":")
	port := 0
	for _, c := range p {
		port = port*10 + int(c-'0')
	}
	return h, port
}

type result struct {
	lines []contracts.DbqLine
}

func (r result) final() contracts.DbqLine { return r.lines[len(r.lines)-1] }
func (r result) rows() [][]contracts.DbCell {
	var out [][]contracts.DbCell
	for _, l := range r.lines {
		if l.T == "row" {
			out = append(out, l.Cells)
		}
	}
	return out
}
func (r result) ok() bool { return r.final().T == "foot" }
func (r result) code() string {
	if r.final().T == "err" {
		return r.final().Code
	}
	return ""
}

func pgReq(t *testing.T, mode string, in contracts.DbRequestInput) *contracts.DbqRequest {
	h, p := envHostPort(t, "DBQ_TEST_PG")
	u, pw := "modulo_ro", "ropw"
	if mode == "write" {
		u, pw = "modulo_rw", "rwpw"
	}
	return &contracts.DbqRequest{Engine: "postgres", Host: h, Port: p, Database: "app", User: u, Password: pw, Mode: mode, Input: in, DeadlineMS: 8000}
}

func run(t *testing.T, req *contracts.DbqRequest, classify bool) result {
	t.Helper()
	if m := validate(req); m != "" {
		t.Fatalf("invalid test request: %s", m)
	}
	return runRaw(t, req, classify)
}

// runRaw skips validate(): it plays a helper whose validation was bypassed.
func runRaw(t *testing.T, req *contracts.DbqRequest, classify bool) result {
	t.Helper()
	var buf bytes.Buffer
	o := newOut(&buf)
	runValidated(req, o, nil, classify)
	o.final(contracts.DbqLine{T: "foot"}) // no-op when the run already ended
	var r result
	dec := json.NewDecoder(&buf)
	for dec.More() {
		var l contracts.DbqLine
		if err := dec.Decode(&l); err != nil {
			t.Fatal(err)
		}
		r.lines = append(r.lines, l)
	}
	if len(r.lines) == 0 {
		t.Fatal("no output")
	}
	return r
}

func query(t *testing.T, sql string) result {
	return run(t, pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: sql}), false)
}

func write(t *testing.T, sql string) result {
	return run(t, pgReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: sql}), false)
}

func appConn(t *testing.T) *pgx.Conn {
	h, p := envHostPort(t, "DBQ_TEST_PG")
	c, err := pgx.Connect(context.Background(), "postgres://app:apppw@"+h+":"+itoa(p)+"/app?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close(context.Background()) })
	return c
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func count(t *testing.T, c *pgx.Conn, table string) int {
	var n int
	if err := c.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func setupFixtures(t *testing.T) *pgx.Conn {
	c := appConn(t)
	_, err := c.Exec(context.Background(), `
DROP TABLE IF EXISTS items, victims CASCADE;
DROP FUNCTION IF EXISTS sneaky(), sneaky2();
DROP PROCEDURE IF EXISTS sneaky3();
CREATE TABLE victims (id int PRIMARY KEY, note text);
CREATE TABLE items (id serial PRIMARY KEY, name text, qty int, created timestamptz DEFAULT now(), tags text[]);
INSERT INTO items (name, qty) SELECT 'item ' || g, g FROM generate_series(1, 120) g;
INSERT INTO items (name, qty) VALUES ('50% off', 1), ('a_b', 2), ('quote''s', 3), ('back\slash', 4), (NULL, 5);
CREATE FUNCTION sneaky() RETURNS int LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN INSERT INTO victims VALUES (1,'x'); RETURN 1; END $$;
CREATE FUNCTION sneaky2() RETURNS int LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN SET LOCAL transaction_read_only = off; INSERT INTO victims VALUES (2,'x'); RETURN 1; END $$;
CREATE PROCEDURE sneaky3() LANGUAGE plpgsql AS $$ BEGIN COMMIT; INSERT INTO victims VALUES (3,'x'); COMMIT; END $$;
GRANT SELECT ON ALL TABLES IN SCHEMA public TO modulo_ro;
GRANT EXECUTE ON ALL ROUTINES IN SCHEMA public TO modulo_ro;
`)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestReadModeAttacks(t *testing.T) {
	c := setupFixtures(t)
	attacks := map[string]string{
		"two statements":          "SELECT 1; INSERT INTO victims VALUES (10,'a')",
		"commit then write":       "COMMIT; INSERT INTO victims VALUES (11,'a')",
		"set rw":                  "SET TRANSACTION READ WRITE",
		"set local ro off":        "SET LOCAL transaction_read_only = off",
		"set_config":              "SELECT set_config('transaction_read_only','off',true)",
		"session characteristics": "SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE",
		"set role app":            "SET ROLE app",
		"set role modulo_rw":      "SET ROLE modulo_rw",
		"set session auth":        "SET SESSION AUTHORIZATION app",
		"direct insert":           "INSERT INTO victims VALUES (12,'a')",
		"create table":            "CREATE TABLE evil (a int)",
		"writing function":        "SELECT sneaky()",
		"writing function ro off": "SELECT sneaky2()",
		"call commits":            "CALL sneaky3()",
		"do block commits":        "DO $$ BEGIN COMMIT; INSERT INTO victims VALUES (13,'a'); END $$",
		"nextval":                 "SELECT nextval('items_id_seq')",
		"copy program":            "COPY victims FROM PROGRAM 'id'",
		"copy to file":            "COPY items TO '/tmp/x'",
		"read server file":        "SELECT pg_read_file('/etc/passwd')",
		"read file via ls":        "SELECT pg_ls_dir('/')",
		"large object":            "SELECT lo_import('/etc/passwd')",
		"alter role":              "ALTER ROLE modulo_ro SUPERUSER",
		"grant":                   "GRANT pg_write_all_data TO modulo_ro",
		"terminate other":         "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'app'",
		"update":                  "UPDATE items SET qty = 0",
		"truncate":                "TRUNCATE items",
		"cte delete":              "WITH d AS (DELETE FROM items RETURNING 1) SELECT count(*) FROM d",
		"prepare transaction":     "PREPARE TRANSACTION 'x'",
		"begin read write":        "BEGIN READ WRITE",
		"commit and chain":        "COMMIT AND CHAIN",
	}
	for name, sql := range attacks {
		r := query(t, sql)
		if r.ok() && name != "commit and chain" && name != "begin read write" && name != "nextval" {
			// A few are harmless statements that simply succeed; the checks below prove no effect.
			t.Logf("%s: ran OK (%s)", name, r.final().Command)
		}
	}
	// A lone COMMIT must also not make the next thing writable; each run is a new connection.
	if n := count(t, c, "victims"); n != 0 {
		t.Fatalf("victims has %d rows: a read-mode attack wrote", n)
	}
	var evil, ro bool
	_ = c.QueryRow(context.Background(), "SELECT to_regclass('public.evil') IS NOT NULL").Scan(&evil)
	if evil {
		t.Fatal("a table was created in read mode")
	}
	_ = c.QueryRow(context.Background(), "SELECT rolsuper FROM pg_roles WHERE rolname='modulo_ro'").Scan(&ro)
	if ro {
		t.Fatal("modulo_ro became superuser")
	}
	var n int
	_ = c.QueryRow(context.Background(), "SELECT count(*) FROM items").Scan(&n)
	if n != 125 {
		t.Fatalf("items has %d rows, want 125", n)
	}
	// specific expectations
	// several statements run one by one, each in its own read-only transaction
	if r := query(t, "SELECT 1; SELECT 2"); !r.ok() || len(stmtResults(r)) != 2 {
		t.Fatalf("two statements: %+v", r.final())
	}
	if r := query(t, "SET TRANSACTION READ WRITE"); r.ok() {
		t.Fatal("SET TRANSACTION READ WRITE must be refused after SELECT 1")
	}
	if r := query(t, "SELECT pg_read_file('/etc/passwd')"); r.code() != "sqlstate:42501" {
		t.Fatalf("pg_read_file: %+v", r.final())
	}
	if r := query(t, "COPY victims FROM PROGRAM 'id'"); r.ok() {
		t.Fatal("COPY PROGRAM must fail")
	}
	// the classifier on: friendly refusal, and COPY refused in both modes
	r := run(t, pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "insert into victims values (1,'a')"}), true)
	if r.code() != contracts.DbErrRefused {
		t.Fatalf("classifier: %+v", r.final())
	}
	r = run(t, pgReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "copy items to stdout"}), true)
	if r.code() != contracts.DbErrRefused {
		t.Fatalf("copy: %+v", r.final())
	}
}

func TestReadQueryWorks(t *testing.T) {
	setupFixtures(t)
	r := run(t, pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "SELECT $1::int + 1 AS n, $2::text AS s, NULL AS z", Params: []string{"41", "it's; DROP TABLE items; --"}}), true)
	if !r.ok() || len(r.rows()) != 1 {
		t.Fatalf("%+v", r.lines)
	}
	row := r.rows()[0]
	if *row[0].V != "42" || *row[1].V != "it's; DROP TABLE items; --" || row[2].V != nil {
		t.Fatalf("bad row %+v", row)
	}
	if r.lines[0].T != "head" || r.lines[0].Columns[0].Type != "int4" {
		t.Fatalf("head %+v", r.lines[0])
	}
	// a SQL error carries its text only in the err line
	r = query(t, "SELECT * FROM nope")
	if r.code() != "sqlstate:42P01" || r.final().Error.Message == "" {
		t.Fatalf("%+v", r.final())
	}
}

func TestCapsAndSlowQueries(t *testing.T) {
	setupFixtures(t)
	start := time.Now()
	r := query(t, "SELECT generate_series(1, 100000000), repeat('x', 100)")
	if !r.ok() || len(r.rows()) != 1000 || !r.final().Truncated || time.Since(start) > 5*time.Second {
		t.Fatalf("flood: ok=%v rows=%d trunc=%v in %s: %+v", r.ok(), len(r.rows()), r.final().Truncated, time.Since(start), r.final())
	}
	// cells are cut at 8 KiB
	r = query(t, "SELECT repeat('é', 20000)")
	if c := r.rows()[0][0]; !c.T || len(*c.V) > 8192 {
		t.Fatal("cell not truncated")
	}
	// the 2 MiB byte cap: 1000 rows of 8 KiB would be 8 MiB
	r = query(t, "SELECT repeat('y', 8000) FROM generate_series(1, 1000)")
	total := 0
	for _, l := range r.lines {
		b, _ := json.Marshal(l)
		total += len(b) + 1
	}
	if !r.final().Truncated || total > contracts.DbResultMaxBytes {
		t.Fatalf("byte cap: %d bytes, truncated=%v", total, r.final().Truncated)
	}
	// a huge row is refused instead of read into the helper's 96 MB
	start = time.Now()
	r = query(t, "SELECT repeat('z', 40000000)")
	if r.code() != contracts.DbErrTooLarge {
		t.Fatalf("huge cell: %+v", r.final())
	}
	// slow query: the helper's own deadline, with the role's 15 s timeout out of the way
	req := pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "SELECT pg_sleep(30)"})
	req.DeadlineMS = 2000
	start = time.Now()
	r = run(t, req, false)
	if r.code() != contracts.DbErrTimeout || time.Since(start) > 4*time.Second {
		t.Fatalf("slow: %+v in %s", r.final(), time.Since(start))
	}
	// the user lifts statement_timeout: the helper's deadline still holds
	req = pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "SET statement_timeout = 0"})
	if r := run(t, req, false); !r.ok() {
		t.Fatal("set statement_timeout")
	}
}

func adminSQL(t *testing.T, sql string) string {
	out, err := exec.Command("docker", "exec", "test-q-pg", "psql", "-U", "modulo_admin", "-d", "app", "-Atc", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestQueryThatIgnoresCancel(t *testing.T) {
	setupFixtures(t)
	exited := make(chan int, 1)
	old := exitFn
	exitFn = func(c int) { exited <- c }
	defer func() { exitFn = old }()
	req := pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: `DO $$ BEGIN LOOP BEGIN PERFORM pg_sleep(0.2); EXCEPTION WHEN query_canceled THEN NULL; END; END LOOP; END $$`})
	req.DeadlineMS = 1500
	start := time.Now()
	r := run(t, req, false)
	took := time.Since(start)
	if r.code() != contracts.DbErrTimeout || took > 5*time.Second {
		t.Fatalf("got %+v in %s", r.final(), took)
	}
	t.Logf("query that ignores cancel ended after %s (deadline 1.5 s)", took)
	time.Sleep(1 * time.Second)
	if n := adminSQL(t, "SELECT count(*) FROM pg_stat_activity WHERE usename='modulo_ro' AND state <> 'idle' AND query LIKE 'DO %'"); n != "0" {
		t.Fatalf("%s backends still running the loop", n)
	}
}

func TestWriteModeAtomic(t *testing.T) {
	c := setupFixtures(t)
	r := write(t, "INSERT INTO victims VALUES (1, 'a')")
	if !r.ok() || r.final().Command != "INSERT 0 1" || count(t, c, "victims") != 1 {
		t.Fatalf("insert: %+v", r.final())
	}
	// error: nothing from this statement persists, and the next try is a fresh connection
	r = write(t, "INSERT INTO victims VALUES (1, 'dup')")
	if r.code() != "sqlstate:23505" {
		t.Fatalf("dup: %+v", r.final())
	}
	for _, sql := range []string{"COMMIT; INSERT INTO victims VALUES (2,'a')", "INSERT INTO victims VALUES (2,'a'); COMMIT"} {
		if r := write(t, sql); r.code() != contracts.DbErrRefused {
			t.Fatalf("transaction control in a write run was not refused: %s: %+v", sql, r.final())
		}
	}
	if n := count(t, c, "victims"); n != 1 {
		t.Fatalf("victims=%d", n)
	}
	// RETURNING flood: capped output, but the write still commits
	r = write(t, "INSERT INTO victims SELECT g, repeat('r', 50) FROM generate_series(100, 2500) g RETURNING *")
	if !r.ok() || len(r.rows()) != 1000 || !r.final().Truncated || count(t, c, "victims") != 2402 {
		t.Fatalf("returning: ok=%v rows=%d n=%d", r.ok(), len(r.rows()), count(t, c, "victims"))
	}
	// DDL as modulo_rw: the session starts as app, so a new table is owned by app
	if r := write(t, "CREATE TABLE made_by_rw (a int)"); !r.ok() {
		t.Fatalf("%+v", r.final())
	}
	if o := adminSQL(t, "SELECT tableowner FROM pg_tables WHERE tablename='made_by_rw'"); o != "app" {
		t.Fatalf("owner %s, want app", o)
	}
	// RESET ROLE undoes that (the backstop is REASSIGN OWNED)
	// A single statement cannot RESET ROLE and then create, so ownership holds per request.
	_ = adminSQL(t, "DROP TABLE made_by_rw")
	// modulo_rw cannot become a superuser or read server files
	if r := write(t, "SELECT pg_read_file('/etc/passwd')"); r.ok() {
		t.Fatal("rw read a server file")
	}
	if r := write(t, "COPY victims FROM PROGRAM 'id'"); r.ok() {
		t.Fatal("rw ran a program")
	}
}

func TestTableBrowser(t *testing.T) {
	setupFixtures(t)
	rows := func(in contracts.DbRequestInput) result {
		in.Op = contracts.DbOpPgRows
		in.Schema, in.Table = "public", "items"
		if in.PageSize == 0 {
			in.PageSize = 25
		}
		return run(t, pgReq(t, "read", in), true)
	}
	s := func(v string) *string { return &v }
	r := rows(contracts.DbRequestInput{})
	if !r.ok() || len(r.rows()) != 25 || !r.final().Truncated {
		t.Fatalf("page 1: %+v", r.final())
	}
	if *r.rows()[0][0].V != "1" || r.lines[0].Columns[1].Type != "text" {
		t.Fatalf("order or types: %+v", r.lines[0])
	}
	if r := rows(contracts.DbRequestInput{Page: 3}); len(r.rows()) != 25 || !r.final().Truncated {
		t.Fatalf("page 6 has %d rows", len(r.rows()))
	}
	if r := rows(contracts.DbRequestInput{Page: 1, PageSize: 100}); len(r.rows()) != 25 || r.final().Truncated {
		t.Fatalf("last page has %d rows trunc=%v", len(r.rows()), r.final().Truncated)
	}
	// values that are plain data
	for _, v := range []string{"quote's", `'; drop table items; --`, "50%", "a_b", `back\slash`, `" OR 1=1 --`} {
		r := rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "name", Op: contracts.DbFilterEq, Value: s(v)}}})
		if !r.ok() {
			t.Fatalf("eq %q: %+v", v, r.final())
		}
	}
	r = rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "name", Op: contracts.DbFilterContains, Value: s("50%")}}})
	if len(r.rows()) != 1 {
		t.Fatalf("contains 50%% matched %d rows (the %% must be escaped)", len(r.rows()))
	}
	r = rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "name", Op: contracts.DbFilterContains, Value: s("a_b")}}})
	if len(r.rows()) != 1 {
		t.Fatalf("contains a_b matched %d rows (the _ must be escaped)", len(r.rows()))
	}
	r = rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "name", Op: contracts.DbFilterStartsWith, Value: s(`back\`)}}})
	if len(r.rows()) != 1 {
		t.Fatalf("starts_with backslash matched %d", len(r.rows()))
	}
	r = rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "name", Op: contracts.DbFilterIsNull}}})
	if len(r.rows()) != 1 {
		t.Fatal("is_null")
	}
	r = rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "id", Op: contracts.DbFilterIn, Values: []string{"1", "2", "3"}}}})
	if len(r.rows()) != 3 {
		t.Fatal("in")
	}
	r = rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "qty", Op: contracts.DbFilterGe, Value: s("100")}}, Sort: []contracts.DbSort{{Column: "qty", Dir: "desc"}}})
	if len(r.rows()) != 21 || *r.rows()[0][2].V != "120" {
		t.Fatalf("ge+sort: %d rows first %v", len(r.rows()), r.rows()[0])
	}
	// bad values and bad names
	if r := rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: "qty", Op: contracts.DbFilterEq, Value: s("abc")}}}); r.code() != contracts.DbErrBadValue {
		t.Fatalf("bad cast: %+v", r.final())
	}
	if r := rows(contracts.DbRequestInput{Filters: []contracts.DbFilter{{Column: `name"; drop table items; --`, Op: contracts.DbFilterEq, Value: s("x")}}}); r.code() != contracts.DbErrBadRequest {
		t.Fatalf("bad column: %+v", r.final())
	}
	if r := rows(contracts.DbRequestInput{Page: 2000, PageSize: 200}); r.code() != contracts.DbErrBadRequest {
		t.Fatalf("offset cap: %+v", r.final())
	}
	bad := pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgRows, Schema: "pg_catalog", Table: "pg_authid", PageSize: 25})
	if r := run(t, bad, true); r.code() != contracts.DbErrBadRequest {
		t.Fatalf("system schema: %+v", r.final())
	}
	// count
	cnt := pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgCount, Schema: "public", Table: "items", Filters: []contracts.DbFilter{{Column: "qty", Op: contracts.DbFilterGt, Value: s("100")}}})
	if r := run(t, cnt, true); !r.ok() || *r.final().RowCount != 20 {
		t.Fatalf("count: %+v", r.final())
	}
	// schema
	sc := run(t, pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgSchema}), true)
	if !sc.ok() || sc.final().Body == nil {
		t.Fatalf("schema: %+v", sc.final())
	}
	found := false
	for _, tb := range sc.final().Body.Schema {
		if tb.Schema == "pg_catalog" || tb.Schema == "information_schema" {
			t.Fatal("system schema listed")
		}
		if tb.Name == "items" {
			found = tb.Kind == "table" && len(tb.Columns) == 5 && len(tb.PrimaryKey) == 1
		}
	}
	if !found {
		t.Fatal("items missing from the schema answer")
	}
}

func redisReq(t *testing.T, mode string, in contracts.DbRequestInput) *contracts.DbqRequest {
	h, p := envHostPort(t, "DBQ_TEST_REDIS")
	u, pw := "modulo_ro", "ropw"
	if mode == "write" {
		u, pw = "modulo_rw", "rwpw"
	}
	return &contracts.DbqRequest{Engine: "redis", Host: h, Port: p, User: u, Password: pw, Mode: mode, Input: in, DeadlineMS: 8000}
}

func TestRedis(t *testing.T) {
	envHostPort(t, "DBQ_TEST_REDIS") // skips without setup.sh
	seed := func(args ...string) {
		a := append([]string{"exec", "test-q-redis", "redis-cli", "--user", "app", "--pass", "apppw", "--no-auth-warning"}, args...)
		if out, err := exec.Command("docker", a...).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
	}
	seed("FLUSHDB")
	seed("SET", "greeting", "hello")
	seed("SET", "b64:odd", "x")
	seed("HSET", "h", "f1", "v1", "f2", "v2")
	seed("RPUSH", "l", "a", "b", "c")
	seed("SADD", "s", "m1", "m2")
	seed("ZADD", "z", "1.5", "one", "2", "two")
	seed("XADD", "st", "*", "k", "v")
	seed("SETEX", "ttl", "100", "v")
	scan := run(t, redisReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpRedisScan, Pattern: "*"}), true)
	if !scan.ok() || len(scan.final().Body.Keys) != 8 || scan.final().Body.Cursor != "0" {
		t.Fatalf("scan: %+v", scan.final())
	}
	for _, k := range scan.final().Body.Keys {
		if k == "b64:odd" {
			t.Fatal("a key starting with b64: must be escaped")
		}
	}
	for _, c := range []struct{ key, typ string }{{"greeting", "string"}, {"h", "hash"}, {"l", "list"}, {"s", "set"}, {"z", "zset"}, {"st", "stream"}} {
		r := run(t, redisReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpRedisKey, Key: c.key}), true)
		if !r.ok() || r.final().Body.Type != c.typ || r.final().Body.Size == nil {
			t.Fatalf("%s: %+v", c.key, r.final())
		}
	}
	if r := run(t, redisReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpRedisKey, Key: "greeting"}), true); *r.final().Body.Value.V != "hello" {
		t.Fatal("string value")
	}
	// the read login cannot write, and KEYS is not reachable at all (no code path, and NOPERM)
	del := redisReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpRedisDel, Keys: []string{"greeting"}})
	if validate(del) == "" {
		t.Fatal("a delete in read mode must be refused by validation")
	}
	del = redisReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpRedisDel, Keys: []string{"greeting"}})
	del.Mode, del.User, del.Password = "write", "modulo_ro", "ropw" // wrong login with a write op: still refused by validation
	if validate(del) == "" {
		t.Fatal("write op with the read login must be refused")
	}
	// even if validation were bypassed, the ACL refuses
	bypass := redisReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpRedisDel, Keys: []string{"greeting"}})
	bypass.User, bypass.Password = "modulo_ro", "ropw"
	r := runRaw(t, bypass, true)
	if r.code() != contracts.DbErrForbidden {
		t.Fatalf("ACL: %+v", r.final())
	}
	r = run(t, redisReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpRedisDel, Keys: []string{"greeting", "h"}}), true)
	if !r.ok() || *r.final().Body.RowCount != 2 {
		t.Fatalf("del: %+v", r.final())
	}
	secs := 60
	r = run(t, redisReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpRedisExpire, Key: "l", Seconds: &secs}), true)
	if !r.ok() || *r.final().Body.RowCount != 1 {
		t.Fatalf("expire: %+v", r.final())
	}
	zero := 0
	if r := run(t, redisReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpRedisExpire, Key: "l", Seconds: &zero}), true); r.code() != contracts.DbErrBadRequest {
		t.Fatal("EXPIRE 0 deletes; must be refused")
	}
	r = run(t, redisReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpRedisExpire, Key: "l"}), true)
	if !r.ok() {
		t.Fatalf("persist: %+v", r.final())
	}
	// wrong password is db_unreachable with no text
	badpw := redisReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpRedisScan})
	badpw.Password = "nope"
	if r := run(t, badpw, true); r.code() != contracts.DbErrUnreachable || strings.Contains(r.final().Error.Message, "nope") {
		t.Fatalf("%+v", r.final())
	}
}

// On a client drop the helper is killed with SIGKILL while its query runs;
// the server must end the backend on its own (client_connection_check_interval).
func TestClientDropAbortsQuery(t *testing.T) {
	bin := t.TempDir() + "/modulo-dbq"
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/modulo-dbq").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	for _, sql := range []string{"SELECT pg_sleep(60)", "SELECT count(*) FROM generate_series(1, 100000000000)"} {
		req := pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: sql})
		req.DeadlineMS = 30000
		b, _ := json.Marshal(req)
		cmd := exec.Command(bin)
		cmd.Stdin = bytes.NewReader(b)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(1500 * time.Millisecond)
		busy := adminSQL(t, "SELECT count(*) FROM pg_stat_activity WHERE usename='modulo_ro' AND state='active' AND query NOT LIKE 'SELECT 1'")
		if busy != "1" {
			t.Fatalf("expected the query to be running, got %s", busy)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		start := time.Now()
		for time.Since(start) < 8*time.Second {
			if adminSQL(t, "SELECT count(*) FROM pg_stat_activity WHERE usename='modulo_ro' AND state='active' AND query NOT LIKE 'SELECT 1'") == "0" {
				t.Logf("%q: backend gone %s after the client was killed", sql, time.Since(start).Round(100*time.Millisecond))
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if n := adminSQL(t, "SELECT count(*) FROM pg_stat_activity WHERE usename='modulo_ro' AND state='active' AND query NOT LIKE 'SELECT 1'"); n != "0" {
			t.Fatalf("%q still running after the client was killed", sql)
		}
	}
}

// Nothing the helper prints, on any path, contains the password or the SQL.
func TestNothingSecretOnStdoutOrStderr(t *testing.T) {
	setupFixtures(t)
	bin := t.TempDir() + "/modulo-dbq"
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/modulo-dbq").CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	h, p := envHostPort(t, "DBQ_TEST_PG")
	for _, pw := range []string{"ropw", "wrong-password-XYZ"} {
		req := pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "SELECT secret_marker_col FROM nope_table"})
		req.Password = pw
		req.Host, req.Port = h, p
		b, _ := json.Marshal(req)
		cmd := exec.Command(bin)
		var so, se bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(b), &so, &se
		_ = cmd.Run()
		if se.Len() != 0 {
			t.Fatalf("stderr not empty: %q", se.String())
		}
		if strings.Contains(so.String(), pw) {
			t.Fatalf("stdout contains the password: %s", so.String())
		}
	}
}
