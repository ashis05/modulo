//go:build integration

package dbbrowser

import (
	"context"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/contracts"
)

// Console v2: the agent decides, from the statements themselves, whether the run needs the typed name.
func TestConsoleV2Confirmation(t *testing.T) {
	e := newEnv(t, "admin")
	okShot(e)
	run := func(in contracts.DbRequestInput) db.DbRequest {
		r, job := e.submit(in, e.user)
		if err := e.h.Write(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		return e.row(r.id)
	}
	pg := func(sql string) contracts.DbRequestInput {
		return contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: sql, Confirm: "simple"}
	}
	// any statement that needs the name makes the whole run need it, however the client labelled it
	for _, sql := range []string{
		"insert into t values (1); delete from t",
		"create table a (x int); drop table a",
		"select 1; truncate t",
		"insert into t with d as (delete from u returning *) select * from d",
		"alter table t add column x int, drop column y",
		"select 1; do $$ begin null; end $$",
		"select 1; frobnicate",
	} {
		if row := run(pg(sql)); row.Status != "refused" || row.ErrorCode.String != contracts.DbErrNeedsConfirm {
			t.Fatalf("%q: %+v", sql, row)
		}
	}
	if len(e.fake.OneShotCalls) != 0 {
		t.Fatal("the helper ran for a refused run")
	}
	// the typed name lets the same run through
	if row := run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (1); delete from t", Confirm: "typed", TypedName: e.slug}); row.Status != "done" {
		t.Fatalf("typed: %+v", row)
	}
	// runs that need no name go straight through
	before := len(e.fake.OneShotCalls)
	for _, sql := range []string{
		"insert into t values (1); update t set a = 1 where id = 1; select * from t",
		"create table a (x int); comment on table a is 'x'; alter table a add column y int",
		"select 1; select 2",
	} {
		if row := run(pg(sql)); row.Status != "done" {
			t.Fatalf("%q: %+v", sql, row)
		}
	}
	if len(e.fake.OneShotCalls) != before+3 {
		t.Fatal("the helper did not run for each exempt run")
	}
	// transaction control, COPY, BEGIN ATOMIC, too many statements and params with several statements are refused before the helper
	before = len(e.fake.OneShotCalls)
	for _, in := range []contracts.DbRequestInput{
		pg("begin; insert into t values (1)"),
		pg("insert into t values (1); commit"),
		pg("copy t to stdout"),
		pg("create function f() returns int begin atomic select 1; end"),
		pg(strings.Repeat("select 1;", 51)),
		{Op: contracts.DbOpPgExec, SQL: "select $1; select 2", Params: []string{"1"}, Confirm: "simple"},
	} {
		if row := run(in); row.Status != "refused" || row.ErrorCode.String != contracts.DbErrRefused {
			t.Fatalf("%q: %+v", in.SQL, row)
		}
	}
	if len(e.fake.OneShotCalls) != before {
		t.Fatal("the helper ran for a refused run")
	}
	// audit: statement count and the destructive flag, never SQL
	var all string
	_ = e.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(metadata::text, ' '), '') FROM audit_log WHERE action='database.write'`).Scan(&all)
	if !strings.Contains(all, `"statements": 2`) || !strings.Contains(all, `"destructive": true`) || !strings.Contains(all, `"destructive": false`) || strings.Contains(all, "delete from") || strings.Contains(all, "truncate") {
		t.Fatalf("audit: %s", all)
	}
}

// The helper's answer for several statements is parsed into one entry per statement.
func TestParseHelperStatements(t *testing.T) {
	out := `{"t":"stmt","index":0}
{"t":"head","columns":[{"name":"a","type":"int4"}]}
{"t":"row","cells":[{"v":"1"}]}
{"t":"end","index":0,"row_count":1,"command":"SELECT 1"}
{"t":"stmt","index":1}
{"t":"end","index":1,"row_count":0,"command":"INSERT 0 0"}
{"t":"foot","ms":5}
`
	oc := parseHelper([]byte(out), 0, "internal")
	b := oc.body
	if oc.status != "done" || len(b.Statements) != 2 || len(b.Statements[0].Rows) != 1 || b.Statements[1].Command != "INSERT 0 0" || oc.rows != 1 || len(b.Rows) != 0 {
		t.Fatalf("%+v %+v", oc, b)
	}
	fail := `{"t":"stmt","index":0}
{"t":"end","index":0,"row_count":0,"command":"INSERT 0 1"}
{"t":"err","code":"sqlstate:23505","index":1,"applied":"none","error":{"sqlstate":"23505","message":"dup"}}
`
	oc = parseHelper([]byte(fail), 0, contracts.DbErrInterrupted)
	if oc.status != "failed" || oc.code != "sqlstate:23505" || oc.body.FailedStatement == nil || *oc.body.FailedStatement != 1 || oc.body.Applied != "none" || len(oc.body.Statements) != 1 {
		t.Fatalf("%+v %+v", oc, oc.body)
	}
}
