package migreader

import (
	"context"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dbq"
	"github.com/ashis05/modulo/contracts"
)

// Every statement is a constant the helper accepts as a single read.
func TestStatementsAreSingleReads(t *testing.T) {
	all := []string{DiscoverSQL}
	for _, tl := range Tools {
		all = append(all, tl.SQL)
	}
	for _, q := range all {
		stmts, err := dbq.Split(q)
		if err != nil || len(stmts) != 1 {
			t.Fatalf("not one statement: %q (%v)", q, err)
		}
		if msg := dbq.Refusal(stmts, false, 0); msg != "" {
			t.Fatalf("helper refuses %q: %s", q, msg)
		}
		if cl := dbq.Classify(stmts[0]); cl.Write || cl.Verb != "SELECT" {
			t.Fatalf("not a plain SELECT: %q", q)
		}
		if strings.Contains(q, "$") {
			t.Fatalf("a parameter in a constant statement: %q", q)
		}
	}
	for _, tl := range Tools {
		if !strings.Contains(DiscoverSQL, "'"+tl.Table+"'") {
			t.Errorf("discovery does not look for %s", tl.Table)
		}
		if !strings.Contains(tl.SQL, "LIMIT 201") {
			t.Errorf("%s has no row cap", tl.ID)
		}
	}
	if len(Tools) != 9 {
		t.Fatalf("want 9 tools, have %d", len(Tools))
	}
}

func cell(s string) contracts.DbCell { return contracts.DbCell{V: &s} }

// Only constants ever reach the runner, whatever discovery answers.
func TestOnlyConstantsRunWhateverDiscoveryAnswers(t *testing.T) {
	known := map[string]bool{DiscoverSQL: true}
	for _, tl := range Tools {
		known[tl.SQL] = true
	}
	var ran []string
	run := func(_ context.Context, sql string) (*contracts.DbResultBody, error) {
		ran = append(ran, sql)
		if !known[sql] {
			t.Fatalf("unknown statement ran: %q", sql)
		}
		if sql == DiscoverSQL {
			return &contracts.DbResultBody{Rows: [][]contracts.DbCell{
				{cell("public"), cell("knex_migrations")},
				{cell("public"), cell("x\"; DROP TABLE users; --")},
				{cell("evil"), cell("migrations")},
				{cell("public"), cell("knex_migrations_lock")},
			}}, nil
		}
		return &contracts.DbResultBody{Rows: [][]contracts.DbCell{{cell("001_a.js"), cell("2024-05-06T07:08:09Z"), cell("3")}}}, nil
	}
	res, err := Read(context.Background(), run)
	if err != nil || len(ran) != 2 || !res.Recognized || len(res.Tools) != 1 || res.Tools[0] != "knex" {
		t.Fatalf("res=%+v ran=%d err=%v", res, len(ran), err)
	}
	m := res.Migrations[0]
	if m.Name != "001_a.js" || m.AppliedAt == nil || *m.AppliedAt != "2024-05-06T07:08:09Z" || m.Batch == nil || *m.Batch != 3 {
		t.Fatalf("%+v", m)
	}
}

func TestNothingRecognized(t *testing.T) {
	run := func(context.Context, string) (*contracts.DbResultBody, error) { return &contracts.DbResultBody{}, nil }
	res, err := Read(context.Background(), run)
	if err != nil || res.Recognized || len(res.Migrations) != 0 || res.Tools == nil || res.Migrations == nil {
		t.Fatalf("%+v %v", res, err)
	}
}

func TestCleanName(t *testing.T) {
	got := CleanName("a\x00b\r\nc\x1b[31md\u202ee" + strings.Repeat("x", 500))
	if strings.ContainsAny(got, "\x00\r\n\x1b\u202e") || len([]rune(got)) != contracts.MigrationNameMax {
		t.Fatalf("%q", got)
	}
	if CleanName("bad\xff\xfeutf") != "badutf" {
		t.Fatal("invalid utf-8 kept")
	}
}

func TestTimeParsing(t *testing.T) {
	ms := "1700000000000"
	if p := parseTime(timeEpochMS, cell(ms)); p == nil || *p != "2023-11-14T22:13:20Z" {
		t.Fatal("epoch ms")
	}
	for _, bad := range []string{"9999999999999999", "-5", "abc", "0"} {
		if parseTime(timeEpochMS, cell(bad)) != nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if parseTime(timeNone, cell("2024-01-01T00:00:00Z")) != nil {
		t.Fatal("none kind returned a time")
	}
}

func TestTruncatedAndUnreadable(t *testing.T) {
	run := func(_ context.Context, sql string) (*contracts.DbResultBody, error) {
		switch sql {
		case DiscoverSQL:
			return &contracts.DbResultBody{Rows: [][]contracts.DbCell{{cell("public"), cell("schema_migrations")}, {cell("public"), cell("alembic_version")}}}, nil
		case Tools[5].SQL: // rails
			var rows [][]contracts.DbCell
			for i := 0; i < 201; i++ {
				rows = append(rows, []contracts.DbCell{cell("2024"), {}, {}})
			}
			return &contracts.DbResultBody{Rows: rows}, nil
		}
		return &contracts.DbResultBody{Error: &contracts.DbError{Message: "permission denied"}}, nil
	}
	res, err := Read(context.Background(), run)
	if err != nil || !res.Truncated || len(res.Migrations) != 200 || len(res.Unreadable) != 1 || res.Unreadable[0] != "alembic" {
		t.Fatalf("%+v %v", res.Unreadable, err)
	}
}
