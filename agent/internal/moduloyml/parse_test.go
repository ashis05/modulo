package moduloyml

import (
	"fmt"
	"strings"
	"testing"
)

var off = Offered{
	Postgres: []int{17, 18}, Redis: []int{7, 8},
	DefaultPostgres: 18, DefaultRedis: 8,
}

func parse(s string) (Spec, []Problem) { return Parse(strings.NewReader(s), off) }

func TestValid(t *testing.T) {
	cases := []struct {
		name, in string
		want     Spec
	}{
		{"empty", "", Spec{Version: 1}},
		{"comment only", "# nothing\n", Spec{Version: 1}},
		{"version only", "version: 1\n", Spec{Version: 1}},
		{"null databases", "databases:\n", Spec{Version: 1}},
		{"short postgres", "databases:\n  postgres: 17\n", Spec{Version: 1, Databases: []DB{{"postgres", "postgres", 17, "DATABASE_URL"}}}},
		{"short default", "version: 1\ndatabases:\n  postgres:\n  redis: ~\n", Spec{Version: 1, Databases: []DB{
			{"postgres", "postgres", 18, "DATABASE_URL"}, {"redis", "redis", 8, "REDIS_URL"}}}},
		{"long", "databases:\n  main: {type: postgres, version: 18, env: DB_URL}\n  cache: {type: redis, env: CACHE_URL}\n", Spec{Version: 1, Databases: []DB{
			{"main", "postgres", 18, "DB_URL"}, {"cache", "redis", 8, "CACHE_URL"}}}},
		{"block mapping", "databases:\n  main:\n    type: redis\n    version: 7\n", Spec{Version: 1, Databases: []DB{{"main", "redis", 7, "REDIS_URL"}}}},
		{"crlf", "databases:\r\n  postgres: 18\r\n", Spec{Version: 1, Databases: []DB{{"postgres", "postgres", 18, "DATABASE_URL"}}}},
		{"four", "databases:\n  a: {type: postgres}\n  b: {type: postgres, env: B}\n  c: {type: redis}\n  d: {type: redis, env: D}\n", Spec{Version: 1, Databases: []DB{
			{"a", "postgres", 18, "DATABASE_URL"}, {"b", "postgres", 18, "B"}, {"c", "redis", 8, "REDIS_URL"}, {"d", "redis", 8, "D"}}}},
		{"explicit document start", "---\ndatabases:\n  redis:\n", Spec{Version: 1, Databases: []DB{{"redis", "redis", 8, "REDIS_URL"}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ps := parse(tc.in)
			if len(ps) != 0 {
				t.Fatalf("problems: %v", ps)
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("got %+v want %+v", got, tc.want)
			}
		})
	}
}

func TestRejects(t *testing.T) {
	long := strings.Repeat("a", 129)
	cases := []struct {
		name, in, want string
		line           int // 0 = do not check
	}{
		{"unknown top key", "version: 1\ndatabases:\n  redis:\nports: [80]\n", "unknown key `ports`", 4},
		{"unknown top key first", "volumes: x\n", "cannot set ports, volumes, privileges or networks", 1},
		{"unknown db key", "databases:\n  m:\n    type: redis\n    memory: 9g\n", "unknown key `memory`", 4},
		{"image key", "databases:\n  m: {type: redis, image: evil}\n", "unknown key `image`", 2},
		{"duplicate top key", "databases:\n  redis:\nversion: 1\nversion: 1\n", "duplicate key `version`", 4},
		{"duplicate db key", "databases:\n  redis: 7\n  redis: 8\n", "duplicate key `redis`", 3},
		{"duplicate inner key", "databases:\n  m: {type: redis, type: postgres}\n", "duplicate key `type`", 2},
		{"future version", "version: 2\n", "version 2 is newer than this Modulo understands (1)", 1},
		{"version zero", "version: 0\n", "version must be 1", 1},
		{"version string", "version: \"1\"\n", "version must be the number 1", 1},
		{"version float", "version: 1.0\n", "version must be the number 1", 1},
		{"version negative", "version: -1\n", "version must be the number 1", 1},
		{"version huge", "version: 99999999999999999999\n", "version must be the number 1", 1},
		{"not a mapping", "- a\n- b\n", "must be a mapping", 1},
		{"scalar file", "hello\n", "must be a mapping", 1},
		{"databases list", "databases:\n  - postgres\n", "`databases` must be a mapping", 2},
		{"databases scalar", "databases: yes\n", "`databases` must be a mapping", 1},
		{"five databases", "databases:\n  a: {type: redis}\n  b: {type: redis}\n  c: {type: redis}\n  d: {type: redis}\n  e: {type: redis}\n", "at most 4 databases", 0},
		{"bad version not offered", "databases:\n  postgres: 12\n", "postgres version 12 is not offered (offered: 17, 18)", 2},
		{"redis version not offered", "databases:\n  redis: 17\n", "redis version 17 is not offered", 2},
		{"version float spec", "databases:\n  postgres: 18.0\n", "whole number", 2},
		{"version string spec", "databases:\n  postgres: \"18\"\n", "whole number", 2},
		{"version hex", "databases:\n  postgres: 0x12\n", "whole number", 2},
		{"version octal", "databases:\n  postgres: 0o22\n", "whole number", 2},
		{"version underscore", "databases:\n  postgres: 1_8\n", "whole number", 2},
		{"version bool", "databases:\n  postgres: true\n", "whole number", 2},
		{"long version not offered", "databases:\n  m: {type: postgres, version: 9}\n", "not offered", 2},
		{"long version string", "databases:\n  m: {type: postgres, version: latest}\n", "whole number", 2},
		{"scalar needs known key", "databases:\n  main: 18\n", "the only engines are postgres and redis", 2},
		{"missing type", "databases:\n  m: {version: 18}\n", "missing `type`", 2},
		{"bad type", "databases:\n  m: {type: mysql}\n", "type must be postgres or redis", 2},
		{"type list", "databases:\n  m: {type: [postgres]}\n", "nested deeper than 4", 2},
		{"type int", "databases:\n  m: {type: 5}\n", "type must be postgres or redis", 2},
		{"spec list", "databases:\n  m: [postgres]\n", "must be a version number or a mapping", 2},
		{"bad env lower", "databases:\n  m: {type: redis, env: cache}\n", "not a valid variable name", 2},
		{"bad env digit", "databases:\n  m: {type: redis, env: 1X}\n", "not a valid variable name", 2},
		{"env too long", "databases:\n  m: {type: redis, env: A" + strings.Repeat("B", 128) + "}\n", "longer than 128", 2},
		{"env equals sign", "databases:\n  m: {type: redis, env: \"A=B\"}\n", "not a valid variable name", 2},
		{"env reserved PORT", "databases:\n  m: {type: redis, env: PORT}\n", "reserved", 2},
		{"env reserved HOSTNAME", "databases:\n  m: {type: redis, env: HOSTNAME}\n", "reserved", 2},
		{"env reserved MODULO_", "databases:\n  m: {type: redis, env: MODULO_X}\n", "reserved", 2},
		{"env reserved PATH", "databases:\n  m: {type: redis, env: PATH}\n", "reserved", 2},
		{"env duplicate", "databases:\n  a: {type: redis}\n  b: {type: redis}\n", "already used", 3},
		{"env int", "databases:\n  m: {type: redis, env: 5}\n", "variable name", 2},
		{"slug upper", "databases:\n  Main: {type: redis}\n", "not valid", 2},
		{"slug modulo prefix", "databases:\n  modulo-x: {type: redis}\n", "not valid", 2},
		{"slug double dash", "databases:\n  a--b: {type: redis}\n", "not valid", 2},
		{"slug underscore", "databases:\n  a_b: {type: redis}\n", "not valid", 2},
		{"slug too long", "databases:\n  " + strings.Repeat("a", 31) + ": {type: redis}\n", "not valid", 2},
		{"slug digit start", "databases:\n  1a: {type: redis}\n", "not valid", 2},
		{"slug trailing dash", "databases:\n  a-: {type: redis}\n", "not valid", 2},
		{"key is a mapping", "? {a: b}\n: c\n", "keys must be plain text", 1},
		{"alias", "x: &a 1\ndatabases:\n  redis: *a\n", "", 0},
		{"anchor", "databases: &a\n  redis:\n", "anchors are not allowed", 1},
		{"alias only", "databases:\n  redis: &v 8\n  m: {type: redis, version: *v}\n", "", 0},
		{"merge key", "base: &b {type: redis}\ndatabases:\n  m:\n    <<: *b\n", "", 0},
		{"merge key no anchor", "databases:\n  m:\n    <<: {type: redis}\n", "merge keys are not allowed", 3},
		{"explicit str tag", "databases:\n  postgres: !!int 18\n", "explicit tags are not allowed", 2},
		{"custom tag", "databases:\n  postgres: !evil 18\n", "explicit tags are not allowed", 2},
		{"binary tag", "databases:\n  redis: !!binary aGk=\n", "explicit tags are not allowed", 2},
		{"multi document", "databases:\n  redis:\n---\ndatabases:\n  postgres:\n", "more than one YAML document", 3},
		{"multi document empty second", "version: 1\n---\n", "more than one YAML document", 0},
		{"tab indent", "databases:\n\tredis:\n", "invalid YAML", 2},
		{"too deep", "databases:\n  m:\n    type:\n      - a\n", "nested deeper than 4", 4},
		{"too deep flow", "a: [[[[[1]]]]]\n", "nested deeper than 4", 0},
		{"scalar too long", "databases:\n  m: {type: redis, env: " + long + "}\n", "longer than 128", 2},
		{"too many nodes", "databases:\n  m: {type: redis}\nx: [" + strings.Repeat("1,", 70) + "1]\n", "more than 64 values", 0},
		{"invalid yaml", "databases: [\n", "invalid YAML", 0},
		{"invalid yaml colon", "a: b: c\n", "invalid YAML", 0},
		{"not utf8", "databases:\n  redis: \xff\n", "UTF-8", 0},
		{"nul byte", "databases:\n  redis:\x00\n", "UTF-8", 0},
		{"too big", "# " + strings.Repeat("x", 9*1024) + "\n", "larger than 8 KiB", 0},
		{"exactly over limit", strings.Repeat("#", MaxBytes+1), "larger than 8 KiB", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ps := parse(tc.in)
			if len(ps) == 0 {
				t.Fatalf("accepted: %+v", got)
			}
			if len(got.Databases) != 0 || got.Version != 0 {
				t.Fatalf("spec must be empty on problems: %+v", got)
			}
			if tc.want == "" && tc.line == 0 {
				return
			}
			joined := ""
			found := false
			for _, p := range ps {
				joined += p.String() + "\n"
				if strings.Contains(p.Msg, tc.want) && (tc.line == 0 || p.Line == tc.line) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want %q at line %d, got:\n%s", tc.want, tc.line, joined)
			}
		})
	}
}

func TestExactlyMaxBytesIsAccepted(t *testing.T) {
	in := "version: 1\n" + strings.Repeat("#", MaxBytes-len("version: 1\n")-1) + "\n"
	if len(in) != MaxBytes {
		t.Fatalf("setup: %d", len(in))
	}
	if _, ps := parse(in); len(ps) != 0 {
		t.Fatalf("%v", ps)
	}
}

func TestBillionLaughs(t *testing.T) {
	var b strings.Builder
	b.WriteString("a: &a [x,x,x,x,x,x,x,x,x]\n")
	for i := 'b'; i < 'j'; i++ {
		fmt.Fprintf(&b, "%c: &%c [*%c,*%c,*%c,*%c,*%c,*%c,*%c,*%c,*%c]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	_, ps := parse(b.String())
	if len(ps) == 0 {
		t.Fatal("accepted")
	}
	if !strings.Contains(ps[0].Msg, "not allowed") && !strings.Contains(ps[0].Msg, "values") {
		t.Fatalf("unexpected: %v", ps)
	}
}

func TestProblemsCappedAtTen(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 30; i++ {
		fmt.Fprintf(&b, "k%d: 1\n", i)
	}
	_, ps := parse(b.String())
	if len(ps) != MaxProblems {
		t.Fatalf("got %d problems", len(ps))
	}
}

func TestSeveralProblemsAtOnce(t *testing.T) {
	_, ps := parse("ports: 1\ndatabases:\n  postgres: 12\n  m: {type: x}\n")
	if len(ps) != 3 {
		t.Fatalf("got %v", ps)
	}
}

func TestHostileKeyIsSanitised(t *testing.T) {
	_, ps := parse("\"a`b\\x1b[31m\\n" + strings.Repeat("z", 100) + "\": 1\n")
	if len(ps) != 1 {
		t.Fatalf("%v", ps)
	}
	s := ps[0].Msg
	if strings.ContainsAny(s, "\x1b\n") || len(s) > 200 || strings.Count(s, "`") != 2 {
		t.Fatalf("unsafe message %q", s)
	}
}

func TestProblemString(t *testing.T) {
	if got := (Problem{Line: 7, Msg: "x"}).String(); got != "modulo.yml: line 7: x" {
		t.Fatal(got)
	}
	if got := (Problem{Msg: "x"}).String(); got != "modulo.yml: x" {
		t.Fatal(got)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, fmt.Errorf("boom") }

func TestReadError(t *testing.T) {
	if _, ps := Parse(errReader{}, off); len(ps) != 1 {
		t.Fatal(ps)
	}
}

// infiniteReader never ends: Parse must stop at the limit.
type infiniteReader struct{ n int }

func (r *infiniteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = '#'
	}
	r.n += len(p)
	return len(p), nil
}

func TestBoundedRead(t *testing.T) {
	r := &infiniteReader{}
	_, ps := Parse(r, off)
	if len(ps) == 0 || r.n > 64*1024 {
		t.Fatalf("problems=%v read=%d", ps, r.n)
	}
}

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"", "version: 1\n", "databases:\n  postgres: 18\n  redis:\n",
		"databases:\n  m: {type: redis, env: X}\n", "a: &a [*a]\n", "---\n---\n",
		"<<: *x\n", "!!map {}\n", "databases:\n\tx:\n", "? [a]\n: b\n",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		spec, ps := parse(s)
		if len(ps) > MaxProblems {
			t.Fatalf("%d problems", len(ps))
		}
		if len(ps) > 0 {
			if len(spec.Databases) != 0 {
				t.Fatal("spec returned with problems")
			}
			return
		}
		if spec.Version != 1 || len(spec.Databases) > MaxDatabases {
			t.Fatalf("bad spec %+v", spec)
		}
		seen := map[string]bool{}
		for _, d := range spec.Databases {
			if !slugRe.MatchString(d.Name) || !envRe.MatchString(d.Env) || seen[d.Env] || !off.has(d.Kind, d.Version) {
				t.Fatalf("invalid db %+v", d)
			}
			seen[d.Env] = true
		}
	})
}

// problemsOf returns "line:msg" strings, in the order Parse reports them.
func problemsOf(ps []Problem) []string {
	var out []string
	for _, p := range ps {
		out = append(out, fmt.Sprintf("%d:%s", p.Line, p.Msg))
	}
	return out
}

func TestScalarUnknownEngineMessage(t *testing.T) {
	const tail = "the only engines are postgres and redis; to use another name, write {type: postgres, version: 18}"
	for _, tc := range []struct{ name, in, want string }{
		{"unsupported engine", "databases:\n  mysql: 8\n", "2:database `mysql`: " + tail},
		{"custom name", "databases:\n  cache: 7\n", "2:database `cache`: " + tail},
		{"custom name null", "databases:\n  cache:\n", "2:database `cache`: " + tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ps := parse(tc.in)
			if got := problemsOf(ps); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("got %q", got)
			}
		})
	}
}

func TestAllProblemsPerDatabase(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     []string
	}{
		{"bad type, bad version, bad env, unknown key",
			"databases:\n  m:\n    type: mysql\n    version: abc\n    env: lower\n    port: 1\n",
			[]string{
				"6:unknown key `port` in database `m`. Only type, version and env are allowed",
				"3:type must be postgres or redis",
				"4:version must be a whole number",
				"5:env `lower` is not a valid variable name (use A-Z, 0-9 and _)",
			}},
		{"missing type, bad env",
			"databases:\n  m: {version: 18, env: PORT}\n",
			[]string{
				"2:database `m` is missing `type` (postgres or redis)",
				"2:env `PORT` is reserved",
			}},
		{"bad type, version number is not checked against offered list",
			"databases:\n  m: {type: mysql, version: 9}\n",
			[]string{"2:type must be postgres or redis"}},
		{"good type, unoffered version, bad env",
			"databases:\n  m: {type: redis, version: 99, env: x}\n",
			[]string{
				"2:redis version 99 is not offered (offered: 7, 8)",
				"2:env `x` is not a valid variable name (use A-Z, 0-9 and _)",
			}},
		{"scalar unknown engine with malformed version",
			"databases:\n  mysql: abc\n",
			[]string{
				"2:database `mysql`: the only engines are postgres and redis; to use another name, write {type: postgres, version: 18}",
				"2:version must be a whole number",
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ps := parse(tc.in)
			got := problemsOf(ps)
			// Sorted by line, stable within a line.
			var want []string
			for _, ln := range []int{2, 3, 4, 5, 6} {
				for _, w := range tc.want {
					if strings.HasPrefix(w, fmt.Sprintf("%d:", ln)) {
						want = append(want, w)
					}
				}
			}
			if strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func TestProblemsSortedByLine(t *testing.T) {
	_, ps := parse("databases:\n  a: {type: redis, env: lower}\n  b: {type: redis, env: lower}\nports: 1\n")
	for i := 1; i < len(ps); i++ {
		if ps[i].Line < ps[i-1].Line {
			t.Fatalf("not sorted: %v", problemsOf(ps))
		}
	}
}
