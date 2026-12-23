package dbq

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ashis05/modulo/contracts"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		sql                       string
		verb                      string
		multi, write, destructive bool
	}{
		{"select 1", "SELECT", false, false, false},
		{"  /* hi */ -- x\n INSERT INTO t VALUES (1)", "INSERT", false, true, false},
		{"update t set a=1 where id=2", "UPDATE", false, true, false},
		{"update t set a=1", "UPDATE", false, true, true},
		{"delete from t where id in (select id from u where x)", "DELETE", false, true, false},
		{"delete from t using (select 1 where true) x", "DELETE", false, true, true},
		{"update t set a='where'", "UPDATE", false, true, true},
		{"update t set a=$q$ where $q$", "UPDATE", false, true, true},
		{"drop table t", "DROP", false, true, true},
		{"with x as (delete from t returning 1) select * from x", "WITH", false, false, true},
		{"select 1; drop table t", "SELECT", true, false, true},
		{"select 1;", "SELECT", false, false, false},
		{"select ';' ; ", "SELECT", false, false, false},
		{"commit; insert into t values (1)", "COMMIT", true, false, true},
		{"", "", false, false, true},
		{"copy t to program 'x'", "COPY", false, true, true},
		{"SELECT E'it\\'s; x' ; select 2", "SELECT", true, false, true},
	}
	for _, c := range cases {
		got := Classify(c.sql)
		if got.Verb != c.verb || got.Multi != c.multi || got.Write != c.write || got.Destructive != c.destructive {
			t.Errorf("%q: got %+v, want verb=%s multi=%v write=%v destructive=%v", c.sql, got, c.verb, c.multi, c.write, c.destructive)
		}
	}
}

// The same cases are checked by the panel (panel/tests/db-browser-ui.test.ts) so
// the confirm dialog and this classifier cannot drift apart again.
func TestClassifySharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/classify_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		SQL         string `json:"sql"`
		Verb        string `json:"verb"`
		Multi       bool   `json:"multi"`
		Write       bool   `json:"write"`
		Destructive bool   `json:"destructive"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got := Classify(c.SQL)
		if got.Verb != c.Verb || got.Multi != c.Multi || got.Write != c.Write || got.Destructive != c.Destructive {
			t.Errorf("%q: got %+v, want verb=%s multi=%v write=%v destructive=%v", c.SQL, got, c.Verb, c.Multi, c.Write, c.Destructive)
		}
	}
}

func TestCellTruncatesOnRuneBoundary(t *testing.T) {
	s := strings.Repeat("é", 6000) // 12000 bytes
	c := cell([]byte(s))
	if !c.T || c.V == nil || len(*c.V) > contracts.DbCellMaxBytes || !utf8.ValidString(*c.V) {
		t.Fatalf("bad cut: T=%v len=%d", c.T, len(*c.V))
	}
	if c := cell(nil); c.V != nil {
		t.Fatal("NULL must stay NULL")
	}
	if c := cell([]byte{0xff, 0xfe}); !c.B || c.V == nil {
		t.Fatal("binary must be base64")
	}
}

func TestValidateRefusesMismatches(t *testing.T) {
	ok := contracts.DbqRequest{Engine: "postgres", Host: "db", Port: 5432, Database: "app", User: "modulo_ro", Mode: "read",
		Input: contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "select 1"}}
	if m := validate(&ok); m != "" {
		t.Fatal(m)
	}
	bad := ok
	bad.User = "modulo_rw"
	if validate(&bad) == "" {
		t.Fatal("a read request with the write login must be refused")
	}
	bad = ok
	bad.Input.Op = contracts.DbOpPgExec
	if validate(&bad) == "" {
		t.Fatal("a write op in read mode must be refused")
	}
	bad = ok
	bad.Host = "db; rm"
	if validate(&bad) == "" {
		t.Fatal("bad host")
	}
	bad = ok
	bad.Input.Op = contracts.DbOpRedisScan
	if validate(&bad) == "" {
		t.Fatal("engine/op mismatch")
	}
}

func TestMainBadInputWritesOnlyAnErrLine(t *testing.T) {
	for _, in := range []string{"not json", `{"engine":"postgres","extra":1}`, strings.Repeat("x", MaxRequestBytes+10)} {
		var out bytes.Buffer
		if code := Main(strings.NewReader(in), &out, nil); code != 0 {
			t.Fatalf("exit %d", code)
		}
		var l contracts.DbqLine
		if err := json.Unmarshal(out.Bytes(), &l); err != nil || l.T != "err" || l.Code != contracts.DbErrBadRequest {
			t.Fatalf("got %q", out.String())
		}
		if strings.Contains(out.String(), "xxxx") || strings.Contains(out.String(), "extra") {
			t.Fatal("the answer echoed the input")
		}
	}
}

func TestRedisKeyConvention(t *testing.T) {
	for _, k := range []string{"plain", "b64:tricky", "\xff\xfe", "a:b"} {
		d, ok := decodeKey(encodeKey(k))
		if !ok || d != k {
			t.Fatalf("%q did not round-trip", k)
		}
	}
}

// The same cases are checked by the panel's port of the splitter.
func TestSplitSharedCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/split_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		SQL   string   `json:"sql"`
		Parts []string `json:"parts"`
		Error string   `json:"error"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got, err := Split(c.SQL)
		if c.Error != "" {
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), c.Error) {
				t.Errorf("%q: want an error mentioning %q, got %v", c.SQL, c.Error, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.SQL, err)
			continue
		}
		if len(got) != len(c.Parts) {
			t.Errorf("%q: got %q, want %q", c.SQL, got, c.Parts)
			continue
		}
		for i := range got {
			if got[i] != c.Parts[i] {
				t.Errorf("%q: part %d is %q, want %q", c.SQL, i, got[i], c.Parts[i])
			}
		}
	}
}

func TestSplitLimit(t *testing.T) {
	ok := strings.Repeat("select 1;", MaxStatements)
	if p, err := Split(ok); err != nil || len(p) != MaxStatements {
		t.Fatalf("50 statements must pass: %d %v", len(p), err)
	}
	if _, err := Split(ok + "select 2"); err == nil {
		t.Fatal("51 statements must be refused")
	}
}

func TestRefusal(t *testing.T) {
	refused := []string{
		"begin", "start transaction", "commit", "COMMIT AND CHAIN", "end", "rollback", "abort",
		"savepoint a", "release a", "prepare transaction 'x'", "commit prepared 'x'", "rollback prepared 'x'",
	}
	for _, q := range refused {
		if Refusal([]string{"select 1", q}, true, 0) == "" {
			t.Errorf("%q must be refused in a write run", q)
		}
		if Refusal([]string{q}, false, 0) != "" {
			t.Errorf("%q is left to the read-only transaction in a read run", q)
		}
	}
	for _, q := range []string{"prepare p as select 1", "select 1", "insert into t values (1)", "set local x = 1"} {
		if m := Refusal([]string{q}, true, 0); m != "" {
			t.Errorf("%q must pass: %s", q, m)
		}
	}
	for _, write := range []bool{false, true} {
		if Refusal([]string{"copy t to stdout"}, write, 0) == "" || Refusal([]string{"select 1", "copy t from stdin"}, write, 0) == "" {
			t.Error("COPY is refused in any position")
		}
	}
	if Refusal([]string{"select $1", "select 2"}, false, 1) == "" {
		t.Error("parameters need a single statement")
	}
	if Refusal([]string{"select $1"}, false, 1) != "" {
		t.Error("one statement may have parameters")
	}
}
