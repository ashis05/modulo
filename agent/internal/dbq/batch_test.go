package dbq

import (
	"strings"
	"testing"

	"github.com/ashis05/modulo/contracts"
)

func sp(s string) *string { return &s }

func okBatch() contracts.DbRequestInput {
	return contracts.DbRequestInput{
		Op:    contracts.DbOpPgExec,
		Check: &contracts.DbBatchCheck{Schema: "public", Table: "t", PrimaryKey: []string{"id"}, WriteColumns: []string{"a"}},
		Batch: []contracts.DbBatchStmt{
			{SQL: `UPDATE "public"."t" SET "a" = $1 WHERE "id" = $2 AND "a"::text IS NOT DISTINCT FROM $3::text`, Params: []*string{sp("x"), sp("1"), nil}, ExpectedRows: 1},
			{SQL: `INSERT INTO "public"."t" ("a") VALUES ($1)`, Params: []*string{nil}, ExpectedRows: 1},
			{SQL: `DELETE FROM "public"."t" WHERE "id" = $1`, Params: []*string{sp("2")}, ExpectedRows: 1},
		},
	}
}

func TestBatchProblem(t *testing.T) {
	in := okBatch()
	if m := BatchProblem(&in); m != "" {
		t.Fatalf("a good batch was refused: %s", m)
	}
	cases := map[string]func(*contracts.DbRequestInput){
		"empty":            func(i *contracts.DbRequestInput) { i.Batch = nil },
		"sql alongside":    func(i *contracts.DbRequestInput) { i.SQL = "SELECT 1" },
		"params alongside": func(i *contracts.DbRequestInput) { i.Params = []string{"1"} },
		"no check":         func(i *contracts.DbRequestInput) { i.Check = nil },
		"no primary key":   func(i *contracts.DbRequestInput) { i.Check.PrimaryKey = nil },
		"select":           func(i *contracts.DbRequestInput) { i.Batch[0].SQL = "SELECT 1" },
		"drop":             func(i *contracts.DbRequestInput) { i.Batch[0].SQL = "DROP TABLE t" },
		"unguarded delete": func(i *contracts.DbRequestInput) { i.Batch[2].SQL = `DELETE FROM t` },
		"unguarded update": func(i *contracts.DbRequestInput) { i.Batch[0].SQL = `UPDATE t SET a = $1` },
		"two statements": func(i *contracts.DbRequestInput) {
			i.Batch[1].SQL = `INSERT INTO t (a) VALUES ($1); DELETE FROM t WHERE id = 1`
		},
		"cte": func(i *contracts.DbRequestInput) {
			i.Batch[1].SQL = `WITH x AS (DELETE FROM t WHERE id = 1 RETURNING 1) INSERT INTO t (a) VALUES ($1)`
		},
		"huge value": func(i *contracts.DbRequestInput) {
			i.Batch[0].Params[0] = sp(strings.Repeat("x", contracts.DbMaxBatchParamBytes+1))
		},
		"negative expected": func(i *contracts.DbRequestInput) { i.Batch[0].ExpectedRows = -1 },
		"not pg.exec":       func(i *contracts.DbRequestInput) { i.Op = contracts.DbOpPgQuery },
		"too many params": func(i *contracts.DbRequestInput) {
			i.Batch[0].Params = make([]*string, contracts.DbMaxBatchStmtParams+1)
		},
	}
	for name, mut := range cases {
		in := okBatch()
		mut(&in)
		if BatchProblem(&in) == "" {
			t.Errorf("%s: was not refused", name)
		}
	}
}

func TestBatchCap50(t *testing.T) {
	mk := func(n int) contracts.DbRequestInput {
		in := okBatch()
		in.Batch = nil
		for i := 0; i < n; i++ {
			in.Batch = append(in.Batch, contracts.DbBatchStmt{SQL: `DELETE FROM "public"."t" WHERE "id" = $1`, Params: []*string{sp("1")}, ExpectedRows: 1})
		}
		return in
	}
	in := mk(50)
	if m := BatchProblem(&in); m != "" {
		t.Fatalf("50 edits refused: %s", m)
	}
	in = mk(51)
	if m := BatchProblem(&in); !strings.Contains(m, "at most 50") {
		t.Fatalf("51 edits: %q", m)
	}
}

func TestBatchValidateInHelper(t *testing.T) {
	in := okBatch()
	req := &contracts.DbqRequest{Engine: "postgres", Host: "h", Port: 5432, Database: "app", User: "modulo_rw", Mode: "write", Input: in}
	if m := validate(req); m != "" {
		t.Fatalf("valid batch: %s", m)
	}
	req.Mode, req.User = "read", "modulo_ro"
	if validate(req) == "" {
		t.Fatal("a batch in read mode was accepted")
	}
	req.Mode, req.User = "write", "modulo_rw"
	req.Input.Batch = append(req.Input.Batch, make([]contracts.DbBatchStmt, 60)...)
	if validate(req) == "" {
		t.Fatal("an oversized batch was accepted")
	}
}

func TestBatchReason(t *testing.T) {
	for code, want := range map[string]string{"23505": "duplicate_key", "23503": "foreign_key", "23502": "not_null", "23514": "check", "42501": "no_permission", "22P02": "other"} {
		if got := batchReason(code); got != want {
			t.Errorf("%s: %s, want %s", code, got, want)
		}
	}
}
