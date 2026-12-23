//go:build integration

package dbq

// Console v2: several statements per run. Same containers as dbq_integration_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5/pgtype"
)

// stmtRes is the per-statement part of a multi-statement answer.
type stmtRes struct {
	cols      []contracts.DbColumn
	rows      [][]contracts.DbCell
	cmd       string
	truncated bool
}

func stmtResults(r result) []stmtRes {
	var out []stmtRes
	for _, l := range r.lines {
		if len(out) == 0 && l.T != "stmt" {
			continue // a single statement has no stmt markers
		}
		switch l.T {
		case "stmt":
			out = append(out, stmtRes{})
		case "head":
			out[len(out)-1].cols = l.Columns
		case "row":
			out[len(out)-1].rows = append(out[len(out)-1].rows, l.Cells)
		case "end":
			out[len(out)-1].cmd, out[len(out)-1].truncated = l.Command, l.Truncated
		}
	}
	return out
}

func TestMultiStatementRead(t *testing.T) {
	setupFixtures(t)
	r := query(t, "SELECT 1 AS a; select 'x;y' AS b, 2; SELECT count(*) FROM items;")
	got := stmtResults(r)
	if !r.ok() || len(got) != 3 || got[0].cmd != "SELECT 1" || got[2].rows[0][0].V == nil || *got[2].rows[0][0].V != "125" {
		t.Fatalf("multi read: ok=%v %+v", r.ok(), got)
	}
	if *got[1].rows[0][0].V != "x;y" {
		t.Fatal("a semicolon inside a string was split")
	}
	// a single statement keeps the old, flat answer
	r = query(t, "SELECT 1")
	if len(stmtResults(r)) != 0 || len(r.rows()) != 1 {
		t.Fatal("single statement answer changed shape")
	}
	// the failing statement is named, earlier results stay
	r = query(t, "SELECT 1; SELECT * FROM no_such_table; SELECT 3")
	if r.code() != "sqlstate:42P01" || r.final().Index == nil || *r.final().Index != 1 || len(stmtResults(r)) != 2 {
		t.Fatalf("failure: %+v", r.final())
	}
	// 50 pass, 51 are refused, and parameters need one statement
	if r := query(t, strings.Repeat("SELECT 1;", 50)); !r.ok() || len(stmtResults(r)) != 50 {
		t.Fatalf("50: %+v", r.final())
	}
	if r := query(t, strings.Repeat("SELECT 1;", 51)); r.code() != contracts.DbErrRefused {
		t.Fatalf("51: %+v", r.final())
	}
	req := pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "SELECT $1::int; SELECT 2", Params: []string{"1"}})
	if r := run(t, req, false); r.code() != contracts.DbErrRefused {
		t.Fatalf("params with two statements: %+v", r.final())
	}
	// BEGIN ATOMIC is refused with a message, COPY in any position too
	for _, q := range []string{"CREATE FUNCTION f() RETURNS int LANGUAGE sql BEGIN ATOMIC SELECT 1; END", "SELECT 1; COPY items TO STDOUT"} {
		if r := query(t, q); r.code() != contracts.DbErrRefused {
			t.Fatalf("%s: %+v", q, r.final())
		}
	}
	if r := query(t, "SELECT 1; SELECT $$a;b$$ ; SELECT 2"); !r.ok() {
		t.Fatalf("dollar quote: %+v", r.final())
	}
}

var multiAttacks = []string{
	"COMMIT; INSERT INTO victims VALUES (20,'a')",
	"COMMIT AND CHAIN; INSERT INTO victims VALUES (21,'a')",
	"COMMIT AND CHAIN; COMMIT AND CHAIN; INSERT INTO victims VALUES (22,'a')",
	"ROLLBACK; INSERT INTO victims VALUES (23,'a')",
	"END; INSERT INTO victims VALUES (24,'a')",
	"SET TRANSACTION READ WRITE; INSERT INTO victims VALUES (25,'a')",
	"SET SESSION CHARACTERISTICS AS TRANSACTION READ WRITE; INSERT INTO victims VALUES (26,'a')",
	"SET default_transaction_read_only = off; INSERT INTO victims VALUES (27,'a')",
	"SET SESSION default_transaction_read_only = off; COMMIT; INSERT INTO victims VALUES (28,'a')",
	"SELECT set_config('default_transaction_read_only','off',false); INSERT INTO victims VALUES (29,'a')",
	"BEGIN READ WRITE; INSERT INTO victims VALUES (30,'a')",
	"START TRANSACTION READ WRITE; INSERT INTO victims VALUES (31,'a')",
	"SELECT sneaky(); SELECT sneaky2()",
	"COMMIT; SELECT sneaky()",
	"COMMIT AND CHAIN; SELECT sneaky(); CALL sneaky3()",
	"PREPARE p AS INSERT INTO victims VALUES (32,'a'); EXECUTE p",
	"PREPARE p2 AS SELECT sneaky(); EXECUTE p2; EXECUTE p2",
	"SAVEPOINT s; RELEASE s; INSERT INTO victims VALUES (33,'a')",
	"RESET ALL; INSERT INTO victims VALUES (34,'a')",
	"SET ROLE app; INSERT INTO victims VALUES (35,'a')",
	"DO $$ BEGIN COMMIT; INSERT INTO victims VALUES (36,'a'); END $$; INSERT INTO victims VALUES (37,'a')",
}

// Every attack runs with the classifier OFF: the barrier is a read-only
// transaction per statement and the role's privileges.
func TestMultiStatementReadAttacks(t *testing.T) {
	c := setupFixtures(t)
	attacks := multiAttacks
	for _, sql := range attacks {
		r := query(t, sql)
		if r.ok() {
			t.Errorf("attack ran to the end without an error: %s", sql)
		}
		if n := count(t, c, "victims"); n != 0 {
			t.Fatalf("victims has %d rows after: %s", n, sql)
		}
	}
	// a COMMIT on its own is harmless and the statement after it still runs read-only
	r := query(t, "COMMIT; SELECT 1")
	if !r.ok() || len(stmtResults(r)) != 2 {
		t.Fatalf("commit then select: %+v", r.final())
	}
	// and with the classifier ON the first write-looking statement is refused up front
	r = run(t, pgReq(t, "read", contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "SELECT 1; INSERT INTO victims VALUES (1,'a')"}), true)
	if r.code() != contracts.DbErrRefused {
		t.Fatalf("classifier: %+v", r.final())
	}
}

func TestMultiStatementWrite(t *testing.T) {
	c := setupFixtures(t)
	r := write(t, "INSERT INTO victims VALUES (1,'a'); INSERT INTO victims VALUES (2,'b') RETURNING id; SELECT count(*) FROM victims")
	got := stmtResults(r)
	if !r.ok() || len(got) != 3 || got[0].cmd != "INSERT 0 1" || *got[2].rows[0][0].V != "2" || count(t, c, "victims") != 2 {
		t.Fatalf("multi write: ok=%v %+v", r.ok(), got)
	}
	// the third statement fails: everything rolls back, and the answer says so
	r = write(t, "INSERT INTO victims VALUES (3,'c'); INSERT INTO victims VALUES (4,'d'); INSERT INTO victims VALUES (1,'dup'); INSERT INTO victims VALUES (5,'e')")
	f := r.final()
	if f.Code != "sqlstate:23505" || f.Index == nil || *f.Index != 2 || f.Applied != "none" || count(t, c, "victims") != 2 {
		t.Fatalf("rollback: %+v n=%d", f, count(t, c, "victims"))
	}
	// DDL then DML in one run is one transaction, too
	r = write(t, "CREATE TABLE multi_t (a int); INSERT INTO multi_t VALUES (1); INSERT INTO multi_t VALUES ('x')")
	if r.ok() || adminSQL(t, "SELECT to_regclass('public.multi_t') IS NOT NULL") != "f" {
		t.Fatalf("ddl rollback: %+v", r.final())
	}
	// a failed COMMIT (deferred constraint) rolls everything back and says nothing applied
	if _, err := c.Exec(context.Background(), "DROP TABLE IF EXISTS child, parent; CREATE TABLE parent (id int PRIMARY KEY); CREATE TABLE child (p int REFERENCES parent(id) DEFERRABLE INITIALLY DEFERRED); GRANT ALL ON parent, child TO modulo_rw"); err != nil {
		t.Fatal(err)
	}
	r = write(t, "INSERT INTO child VALUES (99); SELECT 1")
	if r.code() != "sqlstate:23503" || r.final().Applied != "none" || count(t, c, "child") != 0 {
		t.Fatalf("failed commit: %+v", r.final())
	}
	// transaction control is refused up front, nothing runs
	for _, q := range []string{"BEGIN", "START TRANSACTION", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT a", "RELEASE a", "PREPARE TRANSACTION 'x'", "COMMIT PREPARED 'x'", "ROLLBACK PREPARED 'x'", "COMMIT AND CHAIN"} {
		r := write(t, "INSERT INTO victims VALUES (50,'z'); "+q)
		if r.code() != contracts.DbErrRefused || count(t, c, "victims") != 2 {
			t.Fatalf("%s: %+v", q, r.final())
		}
	}
	if r := write(t, "SELECT 1; COPY victims TO STDOUT"); r.code() != contracts.DbErrRefused {
		t.Fatalf("copy: %+v", r.final())
	}
}

func TestMultiStatementSizeCaps(t *testing.T) {
	setupFixtures(t)
	one := "SELECT repeat('y', 8000) FROM generate_series(1, 200)"
	r := query(t, strings.Repeat(one+";", 5))
	total := 0
	for _, l := range r.lines {
		b, _ := json.Marshal(l)
		total += len(b) + 1
	}
	got := stmtResults(r)
	if !r.ok() || len(got) != 5 || !r.final().Truncated || total > contracts.DbResultMaxBytes {
		t.Fatalf("shared byte cap: ok=%v n=%d trunc=%v total=%d", r.ok(), len(got), r.final().Truncated, total)
	}
	if !got[4].truncated {
		t.Fatal("the last statement must be marked truncated once the budget is gone")
	}
	// the row cap is per statement
	r = query(t, "SELECT g FROM generate_series(1, 5000) g; SELECT g FROM generate_series(1, 5000) g")
	got = stmtResults(r)
	if !r.ok() || len(got) != 2 || len(got[0].rows) != 1000 || len(got[1].rows) != 1000 || !got[0].truncated || !got[1].truncated {
		t.Fatalf("row cap: %d %d", len(got[0].rows), len(got[1].rows))
	}
}

// The attacks again, with the role's own protections removed: modulo_ro may write
// to victims and is no longer read-only by default. Only the helper's
// transaction layer (a read-only transaction per statement) stands in the way.
// Mutation-checked: this fails with a plain BEGIN, and without the
// per-statement transaction.
func TestReadAttacksTransactionLayerAlone(t *testing.T) {
	c := setupFixtures(t)
	adminSQL(t, "GRANT INSERT, UPDATE, DELETE ON victims TO modulo_ro; ALTER ROLE modulo_ro RESET default_transaction_read_only")
	t.Cleanup(func() {
		adminSQL(t, "REVOKE INSERT, UPDATE, DELETE ON victims FROM modulo_ro; ALTER ROLE modulo_ro SET default_transaction_read_only = on")
	})
	if _, err := c.Exec(context.Background(), "INSERT INTO victims VALUES (1000, 'keep')"); err != nil {
		t.Fatal(err)
	}
	attacks := append([]string{
		"INSERT INTO victims VALUES (40,'a')",
		"UPDATE victims SET note = 'x'",
		"DELETE FROM victims",
		"SELECT 1; INSERT INTO victims VALUES (41,'a')",
	}, multiAttacks...)
	for _, sql := range attacks {
		if r := query(t, sql); r.ok() {
			t.Errorf("attack ran to the end without an error: %s", sql)
		}
		if n := count(t, c, "victims"); n != 1 {
			t.Fatalf("victims has %d rows after: %s", n, sql)
		}
		var note string
		if err := c.QueryRow(context.Background(), "SELECT note FROM victims WHERE id = 1000").Scan(&note); err != nil || note != "keep" {
			t.Fatalf("the kept row changed (%v, %q) after: %s", err, note, sql)
		}
	}
}

// Fifty SELECT * over a 900-column row must not push the helper's output past
// what the agent reads (2 MiB + 256 KiB), or a committed write would lose its answer.
func TestHelperOutputStaysUnderTheAgentCap(t *testing.T) {
	c := setupFixtures(t)
	defs := make([]string, 900)
	for i := range defs {
		defs[i] = "column_number_" + itoa(i) + " text"
	}
	if _, err := c.Exec(context.Background(), "DROP TABLE IF EXISTS wide; CREATE TABLE wide ("+strings.Join(defs, ", ")+"); INSERT INTO wide DEFAULT VALUES; GRANT SELECT ON wide TO modulo_ro, modulo_rw"); err != nil {
		t.Fatal(err)
	}
	sel := "SELECT * FROM wide"
	for _, mode := range []string{"read", "write"} {
		op := contracts.DbOpPgQuery
		if mode == "write" {
			op = contracts.DbOpPgExec
		}
		r := run(t, pgReq(t, mode, contracts.DbRequestInput{Op: op, SQL: strings.Repeat(sel+";", 50)}), false)
		total := 0
		for _, l := range r.lines {
			b, _ := json.Marshal(l)
			total += len(b) + 1
		}
		if total > contracts.DbResultMaxBytes+256<<10 || total > contracts.DbResultMaxBytes {
			t.Fatalf("%s: %d bytes of output", mode, total)
		}
		if !r.ok() || !r.final().Truncated {
			t.Fatalf("%s: ok=%v truncated=%v", mode, r.ok(), r.final().Truncated)
		}
	}
}

// A write run whose transaction ends under it (here with a COMMIT slipped past
// the up-front refusal) must say that earlier changes may have been applied.
func TestWriteRunWhoseTransactionEndsEarly(t *testing.T) {
	c := setupFixtures(t)
	req := pgReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpPgExec})
	var buf bytes.Buffer
	s := &sess{req: req, o: newOut(&buf), start: time.Now(), deadline: 8 * time.Second}
	conn, err := connectPG(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	s.multi.Store(true)
	s.consoleWrite(&pgState{conn: conn, tm: pgtype.NewMap()}, []string{
		"INSERT INTO victims VALUES (60,'a')", "COMMIT", "INSERT INTO victims VALUES (61,'b')",
	}, 1000)
	var last contracts.DbqLine
	dec := json.NewDecoder(&buf)
	for dec.More() {
		if err := dec.Decode(&last); err != nil {
			t.Fatal(err)
		}
	}
	if last.T != "err" || last.Code != contracts.DbErrInterrupted || last.Applied != "maybe" || last.Index == nil || *last.Index != 1 {
		t.Fatalf("%+v", last)
	}
	if n := count(t, c, "victims"); n != 1 {
		t.Fatalf("the committed row should be there and the third statement must not have run: %d", n)
	}
}

// The deadline or a cancel that lands between statements stops the run, and a
// write run rolls back.
func TestAbortBetweenStatements(t *testing.T) {
	c := setupFixtures(t)
	req := pgReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpPgExec})
	var buf bytes.Buffer
	s := &sess{req: req, o: newOut(&buf), start: time.Now(), deadline: 8 * time.Second}
	conn, err := connectPG(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	s.multi.Store(true)
	s.abortCode.Store(contracts.DbErrTimeout) // the deadline fired before the run got going
	s.consoleWrite(&pgState{conn: conn, tm: pgtype.NewMap()}, []string{"INSERT INTO victims VALUES (70,'a')", "SELECT 1"}, 1000)
	var last contracts.DbqLine
	dec := json.NewDecoder(&buf)
	for dec.More() {
		_ = dec.Decode(&last)
	}
	if last.Code != contracts.DbErrTimeout || last.Applied != "none" || last.Index == nil || count(t, c, "victims") != 0 {
		t.Fatalf("%+v", last)
	}
}
