//go:build integration

package dbq

// Batches against the throwaway Postgres (testdata/setup.sh up).

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/contracts"
	"github.com/jackc/pgx/v5"
)

func batchTable(t *testing.T) *pgx.Conn {
	t.Helper()
	c := appConn(t)
	_, err := c.Exec(context.Background(), `
DROP TABLE IF EXISTS bt, bt_nopk, bt_gen CASCADE;
CREATE TABLE bt (id int PRIMARY KEY, name text, doc jsonb, email text UNIQUE);
INSERT INTO bt VALUES (1,'one','{"a": 1}','a@x'), (2,'two',NULL,'b@x'), (3,'three','{}', 'c@x');
CREATE TABLE bt_gen (id int PRIMARY KEY, a int, g int GENERATED ALWAYS AS (a * 2) STORED, i int GENERATED ALWAYS AS IDENTITY);
GRANT SELECT ON ALL TABLES IN SCHEMA public TO modulo_ro;
`)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func batch(t *testing.T, check contracts.DbBatchCheck, stmts ...contracts.DbBatchStmt) result {
	t.Helper()
	return run(t, pgReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpPgExec, Batch: stmts, Check: &check}), true)
}

var btCheck = contracts.DbBatchCheck{Schema: "public", Table: "bt", PrimaryKey: []string{"id"}, WriteColumns: []string{"id", "name", "doc", "email"}}

func upd(col, newV, id, old string, expect int) contracts.DbBatchStmt {
	var nv, ov *string
	if newV != "\x00" {
		nv = sp(newV)
	}
	if old != "\x00" {
		ov = sp(old)
	}
	return contracts.DbBatchStmt{
		SQL:          `UPDATE "public"."bt" SET "` + col + `" = $1 WHERE "id" = $2 AND "` + col + `"::text IS NOT DISTINCT FROM $3::text`,
		Params:       []*string{nv, sp(id), ov},
		ExpectedRows: expect,
	}
}

func cellOf(t *testing.T, c *pgx.Conn, sql string) *string {
	var s *string
	if err := c.QueryRow(context.Background(), sql).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestBatchCommitsAllStatements(t *testing.T) {
	c := batchTable(t)
	r := batch(t, btCheck,
		upd("name", "ONE", "1", "one", 1),
		contracts.DbBatchStmt{SQL: `INSERT INTO "public"."bt" ("id","name","email") VALUES ($1,$2,$3)`, Params: []*string{sp("4"), sp("four"), sp("d@x")}, ExpectedRows: 1},
		contracts.DbBatchStmt{SQL: `DELETE FROM "public"."bt" WHERE "id" = $1`, Params: []*string{sp("3")}, ExpectedRows: 1},
	)
	if !r.ok() {
		t.Fatalf("batch failed: %+v", r.final())
	}
	got := stmtResults(r)
	if len(got) != 3 || got[0].cmd != "UPDATE 1" || got[1].cmd != "INSERT 0 1" || got[2].cmd != "DELETE 1" {
		t.Fatalf("statements: %+v", got)
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=1"); v == nil || *v != "ONE" {
		t.Fatalf("update not applied: %v", v)
	}
	if n := count(t, c, "bt"); n != 3 { // 3 - 1 deleted + 1 inserted
		t.Fatalf("rows: %d", n)
	}
}

func TestBatchRollsBackWhenACountDiffers(t *testing.T) {
	c := batchTable(t)
	r := batch(t, btCheck,
		upd("name", "ONE", "1", "one", 1),
		upd("name", "TWO", "2", "stale value", 1), // the guard misses: 0 rows
		upd("name", "THREE", "3", "three", 1),
	)
	if r.code() != RowChanged {
		t.Fatalf("want row_changed, got %+v", r.final())
	}
	f := r.final()
	if f.Index == nil || *f.Index != 1 || f.Applied != "none" || f.Error == nil || f.Error.Reason != "row_changed" {
		t.Fatalf("which statement: %+v", f)
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=1"); *v != "one" {
		t.Fatalf("statement 1 was not rolled back: %v", *v)
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=3"); *v != "three" {
		t.Fatal("statement 3 ran")
	}
	// a delete of a row that is gone also rolls back
	r = batch(t, btCheck,
		upd("name", "ONE", "1", "one", 1),
		contracts.DbBatchStmt{SQL: `DELETE FROM "public"."bt" WHERE "id" = $1`, Params: []*string{sp("99")}, ExpectedRows: 1},
	)
	if r.code() != RowChanged || *r.final().Index != 1 {
		t.Fatalf("delete of a missing row: %+v", r.final())
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=1"); *v != "one" {
		t.Fatal("not rolled back")
	}
}

func TestBatchNullParams(t *testing.T) {
	c := batchTable(t)
	null := "\x00"
	r := batch(t, btCheck,
		upd("name", null, "1", "one", 1),     // set NULL
		upd("doc", `{"b": 2}`, "2", null, 1), // the old value is NULL: matches IS NULL
		upd("name", "", "3", "three", 1),     // empty string is not NULL
		contracts.DbBatchStmt{SQL: `INSERT INTO "public"."bt" ("id","name") VALUES ($1,$2)`, Params: []*string{sp("5"), nil}, ExpectedRows: 1},
	)
	if !r.ok() {
		t.Fatalf("%+v", r.final())
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=1"); v != nil {
		t.Fatalf("id 1 name should be NULL: %v", *v)
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=3"); v == nil || *v != "" {
		t.Fatalf("id 3 name should be empty, not NULL: %v", v)
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=5"); v != nil {
		t.Fatal("inserted NULL became a value")
	}
	if v := cellOf(t, c, "SELECT doc::text FROM bt WHERE id=2"); v == nil || *v != `{"b": 2}` {
		t.Fatalf("doc: %v", v)
	}
	// NULL old value against a row that is not NULL: 0 rows, rolls back
	r = batch(t, btCheck, upd("doc", `{"z": 1}`, "3", null, 1))
	if r.code() != RowChanged {
		t.Fatalf("NULL guard on a non-NULL value: %+v", r.final())
	}
}

func TestBatchDuplicateKey(t *testing.T) {
	c := batchTable(t)
	r := batch(t, btCheck,
		upd("name", "ONE", "1", "one", 1),
		contracts.DbBatchStmt{SQL: `INSERT INTO "public"."bt" ("id","name") VALUES ($1,$2)`, Params: []*string{sp("1"), sp("dup")}, ExpectedRows: 1},
	)
	f := r.final()
	if r.code() != "sqlstate:23505" || f.Index == nil || *f.Index != 1 || f.Error == nil || f.Error.Reason != "duplicate_key" || f.Applied != "none" {
		t.Fatalf("duplicate key: %+v", f)
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=1"); *v != "one" {
		t.Fatal("the first update was not rolled back")
	}
	// a unique column clash on an update too
	r = batch(t, btCheck, upd("email", "b@x", "1", "a@x", 1))
	if r.code() != "sqlstate:23505" || r.final().Error.Reason != "duplicate_key" {
		t.Fatalf("unique clash: %+v", r.final())
	}
}

func TestBatchCapAndShapeInRun(t *testing.T) {
	batchTable(t)
	var many []contracts.DbBatchStmt
	for i := 0; i < 51; i++ {
		many = append(many, contracts.DbBatchStmt{SQL: `DELETE FROM "public"."bt" WHERE "id" = $1`, Params: []*string{sp("1")}, ExpectedRows: 1})
	}
	// run() calls validate(), which refuses 51; runRaw plays a helper without it.
	req := pgReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpPgExec, Batch: many, Check: &btCheck})
	if validate(req) == "" {
		t.Fatal("validate accepted 51")
	}
	if r := runRaw(t, req, true); r.code() != contracts.DbErrRefused {
		t.Fatalf("51 in the run: %+v", r.final())
	}
	// 50 pass
	req = pgReq(t, "write", contracts.DbRequestInput{Op: contracts.DbOpPgExec, Batch: many[:50], Check: &btCheck})
	req.Input.Batch[0].ExpectedRows = 1
	for i := range req.Input.Batch {
		req.Input.Batch[i].ExpectedRows = 0
		req.Input.Batch[i].Params = []*string{sp("999")}
	}
	if r := run(t, req, true); !r.ok() || len(stmtResults(r)) != 50 {
		t.Fatalf("50: %+v", r.final())
	}
}

func TestBatchCatalogCheck(t *testing.T) {
	c := batchTable(t)
	upd1 := func(col string) contracts.DbBatchStmt { return upd(col, "1", "1", "1", 1) }
	// wrong primary key claim, missing column, generated and identity-always columns, a view-like name
	cases := map[string]contracts.DbBatchCheck{
		"pk differs":    {Schema: "public", Table: "bt", PrimaryKey: []string{"name"}, WriteColumns: []string{"name"}},
		"no such col":   {Schema: "public", Table: "bt", PrimaryKey: []string{"id"}, WriteColumns: []string{"ghost"}},
		"no such table": {Schema: "public", Table: "nope", PrimaryKey: []string{"id"}, WriteColumns: []string{"a"}},
		"generated":     {Schema: "public", Table: "bt_gen", PrimaryKey: []string{"id"}, WriteColumns: []string{"g"}},
		"identity":      {Schema: "public", Table: "bt_gen", PrimaryKey: []string{"id"}, WriteColumns: []string{"i"}},
	}
	for name, ck := range cases {
		r := batch(t, ck, upd1("name"))
		if r.code() != contracts.DbErrRefused {
			t.Errorf("%s: %+v", name, r.final())
		}
	}
	if v := cellOf(t, c, "SELECT name FROM bt WHERE id=1"); *v != "one" {
		t.Fatal("a refused batch changed data")
	}
}

// Postgres writes a boolean as t on the wire but casts it to text as true: the panel sends
// the guard as true or false.
func TestBatchBooleanGuardIsTrueOrFalse(t *testing.T) {
	c := appConn(t)
	if _, err := c.Exec(context.Background(), `DROP TABLE IF EXISTS bt_b; CREATE TABLE bt_b (id int PRIMARY KEY, active bool); INSERT INTO bt_b VALUES (1, true)`); err != nil {
		t.Fatal(err)
	}
	ck := contracts.DbBatchCheck{Schema: "public", Table: "bt_b", PrimaryKey: []string{"id"}, WriteColumns: []string{"active"}}
	stmt := func(old string) contracts.DbBatchStmt {
		return contracts.DbBatchStmt{
			SQL:          `UPDATE "public"."bt_b" SET "active" = $1 WHERE "id" = $2 AND "active"::text IS NOT DISTINCT FROM $3::text`,
			Params:       []*string{sp("f"), sp("1"), sp(old)},
			ExpectedRows: 1,
		}
	}
	if r := batch(t, ck, stmt("t")); r.code() != RowChanged {
		t.Fatalf("the wire text t must not match: %+v", r.final())
	}
	if r := batch(t, ck, stmt("true")); !r.ok() {
		t.Fatalf("true must match: %+v", r.final())
	}
	if v := cellOf(t, c, "SELECT active::text FROM bt_b WHERE id=1"); *v != "false" {
		t.Fatalf("active: %v", *v)
	}
}
