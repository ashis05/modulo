package moduloyml

import (
	"fmt"
	"path"
	"reflect"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/ashis05/modulo/contracts"
)

func parseV2(s string) (SpecV2, []Problem) { return ParseV2(strings.NewReader(s), off) }

const fullV2 = `version: 2
apps:
  shop-api:
    root: services/api
    port: 9000
    health: /healthz
    health_timeout: 120
    memory: 512
    cpu: 1000
    read_only: false
    databases: [main, cache]
databases:
  main: { type: postgres, version: 17, env: DATABASE_URL }
  cache: { type: redis }
`

func TestV2Valid(t *testing.T) {
	cases := []struct {
		name, in string
		want     SpecV2
	}{
		{"version only", "version: 2\n", SpecV2{Version: 2}},
		{"null apps and databases", "version: 2\napps:\ndatabases:\n", SpecV2{Version: 2}},
		{"empty maps", "version: 2\napps: {}\ndatabases: {}\n", SpecV2{Version: 2}},
		{"app with nothing written", "version: 2\napps:\n  web:\n", SpecV2{Version: 2, Apps: []App{
			{Name: "web", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true}}}},
		{"app empty map", "version: 2\napps:\n  web: {}\n", SpecV2{Version: 2, Apps: []App{
			{Name: "web", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true}}}},
		{"one key written", "version: 2\napps:\n  web:\n    port: 3000\n", SpecV2{Version: 2, Apps: []App{
			{Name: "web", Root: ".", Port: 3000, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true, Written: []string{"port"}}}}},
		{"written in fixed order", "version: 2\napps:\n  web:\n    memory: 128\n    root: .\n    read_only: true\n", SpecV2{Version: 2, Apps: []App{
			{Name: "web", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 128, CPU: 500, ReadOnly: true, Written: []string{"root", "memory", "read_only"}}}}},
		{"full", fullV2, SpecV2{Version: 2, Apps: []App{{
			Name: "shop-api", Root: "services/api", Port: 9000, Health: "/healthz", HealthTimeout: 120, Memory: 512, CPU: 1000,
			ReadOnly: false, Databases: []string{"main", "cache"},
			Written: []string{"root", "port", "health", "health_timeout", "memory", "cpu", "read_only", "databases"}}},
			Databases: []DB{{"main", "postgres", 17, "DATABASE_URL"}, {"cache", "redis", 8, "REDIS_URL"}}}},
		{"empty databases list is written", "version: 2\napps:\n  web:\n    databases: []\n", SpecV2{Version: 2, Apps: []App{
			{Name: "web", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true, Databases: []string{}, Written: []string{"databases"}}}}},
		{"shorthand databases and block list", "version: 2\napps:\n  a:\n    databases:\n      - postgres\n      - redis\ndatabases:\n  postgres: 17\n  redis:\n", SpecV2{Version: 2, Apps: []App{
			{Name: "a", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true, Databases: []string{"postgres", "redis"}, Written: []string{"databases"}}},
			Databases: []DB{{"postgres", "postgres", 17, "DATABASE_URL"}, {"redis", "redis", 8, "REDIS_URL"}}}},
		{"database declared after apps", "version: 2\napps:\n  a:\n    databases: [d]\ndatabases:\n  d: {type: postgres}\n", SpecV2{Version: 2, Apps: []App{
			{Name: "a", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true, Databases: []string{"d"}, Written: []string{"databases"}}},
			Databases: []DB{{"d", "postgres", 18, "DATABASE_URL"}}}},
		{"bounds", "version: 2\napps:\n  a: {port: 1, health_timeout: 10, memory: 64, cpu: 100}\n  b: {port: 65535, health_timeout: 300, memory: 4096, cpu: 4000}\n", SpecV2{Version: 2, Apps: []App{
			{Name: "a", Root: ".", Port: 1, HealthTimeout: 10, Memory: 64, CPU: 100, ReadOnly: true, Written: []string{"port", "health_timeout", "memory", "cpu"}},
			{Name: "b", Root: ".", Port: 65535, HealthTimeout: 300, Memory: 4096, CPU: 4000, ReadOnly: true, Written: []string{"port", "health_timeout", "memory", "cpu"}}}}},
		{"crlf", "version: 2\r\napps:\r\n  web:\r\n    port: 80\r\n", SpecV2{Version: 2, Apps: []App{
			{Name: "web", Root: ".", Port: 80, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true, Written: []string{"port"}}}}},
		{"app name with digits and dashes", "version: 2\napps:\n  a1-b2:\n  9lives:\n", SpecV2{Version: 2, Apps: []App{
			{Name: "a1-b2", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true},
			{Name: "9lives", Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true}}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ps := parseV2(tc.in)
			if len(ps) != 0 {
				t.Fatalf("problems: %v", ps)
			}
			// Every app reads as the default timeout when the key is not written.
			for i := range tc.want.Apps {
				if tc.want.Apps[i].ReleaseTimeout == 0 {
					tc.want.Apps[i].ReleaseTimeout = DefaultReleaseTimeout
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// release, release_timeout and rollback.
func TestV2ReleaseKeys(t *testing.T) {
	const base = "version: 2\napps:\n  web:\n"
	cases := []struct {
		name, in      string
		release, back string
		timeout       int
		written       []string
	}{
		{"release only", base + "    release: npx prisma migrate deploy\n", "npx prisma migrate deploy", "", 600, []string{"release"}},
		{"all three", base + "    release: node migrate.js up\n    release_timeout: 300\n    rollback: npx knex migrate:down\n",
			"node migrate.js up", "npx knex migrate:down", 300, []string{"release", "release_timeout", "rollback"}},
		{"written in fixed order", base + "    rollback: b\n    release_timeout: 30\n    release: a\n", "a", "b", 30, []string{"release", "release_timeout", "rollback"}},
		{"timeout only", base + "    release_timeout: 1800\n", "", "", 1800, []string{"release_timeout"}},
		{"quoted", base + "    release: \"echo 'a: b' && true\"\n", "echo 'a: b' && true", "", 600, []string{"release"}},
		{"single quoted number", base + "    release: '123'\n", "123", "", 600, []string{"release"}},
		{"plain scalar with colon inside", base + "    release: ./bin/migrate --url=postgres://x\n", "./bin/migrate --url=postgres://x", "", 600, []string{"release"}},
		{"folded stays one line", base + "    release: >-\n      a\n      b\n", "a b", "", 600, []string{"release"}},
		{"exactly 1024 characters", base + "    release: " + strings.Repeat("a", 1024) + "\n", strings.Repeat("a", 1024), "", 600, []string{"release"}},
		{"1024 multibyte characters", base + "    release: " + strings.Repeat("é", 1024) + "\n", strings.Repeat("é", 1024), "", 600, []string{"release"}},
		{"spaces around words kept", base + "    release: \"  a  b  \"\n", "  a  b  ", "", 600, []string{"release"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ps := parseV2(tc.in)
			if len(ps) != 0 {
				t.Fatalf("problems: %v", ps)
			}
			a := got.Apps[0]
			if a.Release != tc.release || a.Rollback != tc.back || a.ReleaseTimeout != tc.timeout || !reflect.DeepEqual(a.Written, tc.written) {
				t.Fatalf("got %q %q %d %v", a.Release, a.Rollback, a.ReleaseTimeout, a.Written)
			}
		})
	}
	// Not written: defaults, and not file-owned.
	got, _ := parseV2(base + "    port: 80\n")
	if a := got.Apps[0]; a.Release != "" || a.Rollback != "" || a.ReleaseTimeout != 600 || a.Wrote("release") || a.Wrote("release_timeout") || a.Wrote("rollback") {
		t.Fatalf("defaults wrong: %+v", a)
	}
}

func TestV2ReleaseRejects(t *testing.T) {
	const base = "version: 2\napps:\n  web:\n"
	cases := []struct{ name, in, want string }{
		{"empty release", base + "    release: \"\"\n", "release is empty. Remove the line"},
		{"empty rollback", base + "    rollback: ''\n", "rollback is empty. Remove the line"},
		{"null release", base + "    release:\n", "release must be text"},
		{"only spaces", base + "    release: \"   \"\n", "release is only spaces"},
		{"1025 characters", base + "    release: " + strings.Repeat("a", 1025) + "\n", "longer than 1024 characters"},
		{"2000 characters", base + "    rollback: " + strings.Repeat("a", 2000) + "\n", "longer than 1024 characters"},
		{"newline in double quotes", base + "    release: \"a\\nb\"\n", "one line"},
		{"CR", base + "    release: \"a\\rb\"\n", "one line"},
		{"literal block", base + "    release: |\n      a\n      b\n", "one line"},
		{"literal block single line keeps its newline", base + "    release: |\n      a\n", "one line"},
		{"ESC", base + "    release: \"a\\e[31mb\"\n", "one line"},
		{"NUL escape", base + "    release: \"a\\0b\"\n", "one line"},
		{"tab escape", base + "    release: \"a\\tb\"\n", "one line"},
		{"DEL", base + "    release: \"a\\x7fb\"\n", "one line"},
		{"C1 control", base + "    release: \"a\\x85b\"\n", "one line"},
		{"line separator", base + "    release: \"a\\u2028b\"\n", "one line"},
		{"paragraph separator", base + "    release: \"a\\u2029b\"\n", "one line"},
		{"LRM", base + "    release: \"a\\u200eb\"\n", "one line"},
		{"RLM", base + "    rollback: \"a\\u200fb\"\n", "one line"},
		{"RLO", base + "    release: \"a\\u202eb\"\n", "one line"},
		{"LRE", base + "    release: \"a\\u202ab\"\n", "one line"},
		{"RLI", base + "    release: \"a\\u2067b\"\n", "one line"},
		{"PDI", base + "    release: \"a\\u2069b\"\n", "one line"},
		{"number", base + "    release: 123\n", "release must be text"},
		{"bool", base + "    release: true\n", "release must be text"},
		{"float", base + "    rollback: 1.5\n", "rollback must be text"},
		{"list", base + "    release: [a, b]\n", "release must be text"},
		{"map", base + "    release: {a: b}\n", "release must be text"},
		{"binary", base + "    release: !!binary YXNkZg==\n", "explicit tags are not allowed"},
		{"explicit str tag", base + "    release: !!str a\n", "explicit tags are not allowed"},
		{"explicit int tag", base + "    release: !!int 5\n", "explicit tags are not allowed"},
		{"a long value elsewhere is still capped", "version: 2\napps:\n  web:\n    root: " + strings.Repeat("a", 200) + "\n", "value is longer than 128 bytes"},
		{"a huge command", base + "    release: " + strings.Repeat("a", 5000) + "\n", "value is longer than 4096 bytes"},
		{"anchor", base + "    release: &x a\n    rollback: *x\n", "anchors are not allowed"},
		{"timeout 29", base + "    release_timeout: 29\n", "release_timeout must be from 30 to 1800"},
		{"timeout 1801", base + "    release_timeout: 1801\n", "release_timeout must be from 30 to 1800"},
		{"timeout zero", base + "    release_timeout: 0\n", "release_timeout must be from 30 to 1800"},
		{"timeout string", base + "    release_timeout: '60'\n", "release_timeout must be a whole number"},
		{"timeout float", base + "    release_timeout: 60.5\n", "release_timeout must be a whole number"},
		{"timeout negative", base + "    release_timeout: -1\n", "release_timeout must be a whole number"},
		{"duplicate key", base + "    release: a\n    release: b\n", "duplicate key"},
		{"column name", base + "    release_command: a\n", "unknown key `release_command`"},
		{"unknown key lists the new keys", base + "    nope: 1\n", "release, release_timeout, rollback and crates are allowed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, ps := parseV2(tc.in)
			if len(ps) == 0 {
				t.Fatalf("accepted: %+v", spec)
			}
			if len(spec.Apps) != 0 {
				t.Fatal("spec returned with problems")
			}
			var all []string
			for _, p := range ps {
				all = append(all, p.String())
			}
			if !strings.Contains(strings.Join(all, "\n"), tc.want) {
				t.Fatalf("problems %q do not contain %q", all, tc.want)
			}
		})
	}
}

// A version 1 file still refuses the new keys with the version 1 messages.
func TestV1StillRefusesRelease(t *testing.T) {
	if _, ps := Parse(strings.NewReader("version: 1\nrelease: a\n"), off); len(ps) == 0 {
		t.Fatal("version 1 accepted a release key")
	}
}

func TestV2Wrote(t *testing.T) {
	s, ps := parseV2("version: 2\napps:\n  a:\n    port: 8080\n")
	if len(ps) != 0 {
		t.Fatal(ps)
	}
	// Writing the default value is still writing: it is file-owned.
	if !s.Apps[0].Wrote("port") || s.Apps[0].Wrote("memory") {
		t.Fatalf("Written=%v", s.Apps[0].Written)
	}
}

func TestV2Rejects(t *testing.T) {
	long := strings.Repeat("a", 129)
	cases := []struct{ name, in, want string }{
		{"empty file", "", "version: 2"},
		{"comment only", "# hi\n", "version: 2"},
		{"missing version", "apps:\n  a:\n", "version: 2"},
		{"version 1", "version: 1\n", "version must be the number 2"},
		{"version 3", "version: 3\n", "version must be the number 2"},
		{"version string", "version: \"2\"\n", "version must be the number 2"},
		{"not a mapping", "- a\n", "must be a mapping"},
		{"scalar root", "hello\n", "must be a mapping"},
		{"two documents", "version: 2\n---\nversion: 2\n", "more than one YAML document"},
		{"bad yaml", "version: 2\napps: [\n", "invalid YAML"},
		{"unknown top key", "version: 2\nservices: {}\n", "unknown key `services`"},
		{"top env", "version: 2\nenv:\n  A: b\n", "Set them in the panel"},
		{"top environment", "version: 2\nenvironment: {}\n", "Set them in the panel"},
		{"top domain", "version: 2\ndomain: a.com\n", "Set them in the panel"},
		{"top domains", "version: 2\ndomains: [a.com]\n", "Set them in the panel"},
		{"app env", "version: 2\napps:\n  a:\n    env: {A: b}\n", "Set them in the panel"},
		{"app environment", "version: 2\napps:\n  a:\n    environment: [A=b]\n", "Set them in the panel"},
		{"app domain", "version: 2\napps:\n  a:\n    domain: a.com\n", "Set them in the panel"},
		{"app domains", "version: 2\napps:\n  a:\n    domains: [a.com]\n", "Set them in the panel"},
		{"apps not mapping", "version: 2\napps: [a]\n", "`apps` must be a mapping"},
		{"apps scalar", "version: 2\napps: yes\n", "`apps` must be a mapping"},
		{"app not mapping", "version: 2\napps:\n  a: 5\n", "must be a mapping of settings"},
		{"app list", "version: 2\napps:\n  a: [1]\n", "must be a mapping of settings"},
		{"too many apps", "version: 2\napps:\n" + strings.Repeat("  a1: {}\n", 1)[:0] + nApps(9), "at most 8 apps"},
		{"app upper", "version: 2\napps:\n  Web:\n", "app name `Web` is not valid"},
		{"app underscore", "version: 2\napps:\n  my_app:\n", "is not valid"},
		{"app double dash", "version: 2\napps:\n  a--b:\n", "is not valid"},
		{"app leading dash", "version: 2\napps:\n  -a:\n", "is not valid"},
		{"app trailing dash", "version: 2\napps:\n  a-:\n", "is not valid"},
		{"app too long", "version: 2\napps:\n  " + strings.Repeat("a", 41) + ":\n", "is not valid"},
		{"app reserved modulo", "version: 2\napps:\n  modulo:\n", "reserved"},
		{"app reserved s3", "version: 2\napps:\n  s3:\n", "reserved"},
		{"app reserved edge", "version: 2\napps:\n  edge:\n", "reserved"},
		{"app reserved www", "version: 2\napps:\n  www:\n", "reserved"},
		{"app reserved api", "version: 2\napps:\n  api:\n", "reserved"},
		{"app dbg prefix", "version: 2\napps:\n  dbg-0123456789:\n", "reserved"},
		{"duplicate app", "version: 2\napps:\n  a:\n  a:\n", "duplicate key `a`"},
		{"duplicate app key", "version: 2\napps:\n  a:\n    port: 1\n    port: 2\n", "duplicate key `port`"},
		{"duplicate top key", "version: 2\nversion: 2\n", "duplicate key `version`"},
		{"unknown app key", "version: 2\napps:\n  a:\n    image: x\n", "unknown key `image` in app `a`"},
		{"ports mapping", "version: 2\napps:\n  a:\n    ports: [\"80:80\"]\n", "unknown key `ports`"},
		{"volumes", "version: 2\napps:\n  a:\n    volumes: [/:/host]\n", "unknown key `volumes`"},
		{"privileged", "version: 2\napps:\n  a:\n    privileged: true\n", "unknown key `privileged`"},
		{"networks", "version: 2\napps:\n  a:\n    networks: [host]\n", "unknown key `networks`"},
		{"cap_add", "version: 2\napps:\n  a:\n    cap_add: [ALL]\n", "unknown key `cap_add`"},
		{"port zero", "version: 2\napps:\n  a:\n    port: 0\n", "port must be from 1 to 65535"},
		{"port high", "version: 2\napps:\n  a:\n    port: 65536\n", "port must be from 1 to 65535"},
		{"port six digits", "version: 2\napps:\n  a:\n    port: 100000\n", "port must be a whole number"},
		{"port string", "version: 2\napps:\n  a:\n    port: \"80\"\n", "port must be a whole number"},
		{"port float", "version: 2\napps:\n  a:\n    port: 80.5\n", "port must be a whole number"},
		{"port negative", "version: 2\napps:\n  a:\n    port: -1\n", "port must be a whole number"},
		{"port hex", "version: 2\napps:\n  a:\n    port: 0x50\n", "port must be a whole number"},
		{"port null", "version: 2\napps:\n  a:\n    port:\n", "port must be a whole number"},
		{"timeout low", "version: 2\napps:\n  a:\n    health_timeout: 9\n", "health_timeout must be from 10 to 300"},
		{"timeout high", "version: 2\napps:\n  a:\n    health_timeout: 301\n", "health_timeout must be from 10 to 300"},
		{"memory low", "version: 2\napps:\n  a:\n    memory: 63\n", "memory must be from 64 to 4096"},
		{"memory high", "version: 2\napps:\n  a:\n    memory: 4097\n", "memory must be from 64 to 4096"},
		{"cpu low", "version: 2\napps:\n  a:\n    cpu: 99\n", "cpu must be from 100 to 4000"},
		{"cpu high", "version: 2\napps:\n  a:\n    cpu: 4001\n", "cpu must be from 100 to 4000"},
		{"read_only string", "version: 2\napps:\n  a:\n    read_only: \"true\"\n", "read_only must be true or false"},
		{"read_only yes", "version: 2\napps:\n  a:\n    read_only: yes\n", "read_only must be true or false"},
		{"read_only null", "version: 2\napps:\n  a:\n    read_only:\n", "read_only must be true or false"},
		{"read_only number", "version: 2\napps:\n  a:\n    read_only: 1\n", "read_only must be true or false"},
		{"health no slash", "version: 2\napps:\n  a:\n    health: healthz\n", "health must be a path"},
		{"health url", "version: 2\napps:\n  a:\n    health: http://x/y\n", "health must be a path"},
		{"health space", "version: 2\napps:\n  a:\n    health: \"/a b\"\n", "health must be a path"},
		{"health newline", "version: 2\napps:\n  a:\n    health: \"/a\\nb\"\n", "health must be a path"},
		{"health backtick", "version: 2\napps:\n  a:\n    health: \"/a`b\"\n", "health must be a path"},
		{"health number", "version: 2\napps:\n  a:\n    health: 5\n", "health must be a path"},
		{"health null", "version: 2\napps:\n  a:\n    health:\n", "health must be a path"},
		{"root absolute", "version: 2\napps:\n  a:\n    root: /etc\n", "root `/etc` must be a plain relative path"},
		{"root dotdot", "version: 2\napps:\n  a:\n    root: ../x\n", "plain relative path"},
		{"root middle dotdot", "version: 2\napps:\n  a:\n    root: a/../b\n", "plain relative path"},
		{"root only dotdot", "version: 2\napps:\n  a:\n    root: ..\n", "plain relative path"},
		{"root dot slash", "version: 2\napps:\n  a:\n    root: ./a\n", "plain relative path"},
		{"root trailing slash", "version: 2\napps:\n  a:\n    root: a/\n", "plain relative path"},
		{"root doubled slash", "version: 2\napps:\n  a:\n    root: a//b\n", "plain relative path"},
		{"root backslash", "version: 2\napps:\n  a:\n    root: a\\b\n", "plain relative path"},
		{"root empty", "version: 2\napps:\n  a:\n    root: \"\"\n", "plain relative path"},
		{"root space", "version: 2\napps:\n  a:\n    root: \"a b\"\n", "plain relative path"},
		{"root number", "version: 2\napps:\n  a:\n    root: 5\n", "root must be a directory path"},
		{"root null", "version: 2\napps:\n  a:\n    root:\n", "root must be a directory path"},
		{"root long", "version: 2\napps:\n  a:\n    root: " + strings.Repeat("a", 129) + "\n", "longer than 128"},
		{"databases scalar", "version: 2\napps:\n  a:\n    databases: main\ndatabases:\n  main: {type: postgres}\n", "databases must be a list"},
		{"databases mapping", "version: 2\napps:\n  a:\n    databases: {main: 1}\n", "databases must be a list"},
		{"databases null", "version: 2\napps:\n  a:\n    databases:\n", "databases must be a list"},
		{"database undeclared", "version: 2\napps:\n  a:\n    databases: [nope]\n", "database `nope` is not declared"},
		{"database twice", "version: 2\napps:\n  a:\n    databases: [m, m]\ndatabases:\n  m: {type: postgres}\n", "listed twice"},
		{"database item number", "version: 2\napps:\n  a:\n    databases: [5]\ndatabases:\n  m: {type: postgres}\n", "each database must be a name"},
		{"database item map", "version: 2\napps:\n  a:\n    databases: [~]\n", "each database must be a name"},
		{"same env twice", "version: 2\napps:\n  a:\n    databases: [m, n]\ndatabases:\n  m: {type: postgres}\n  n: {type: postgres}\n", "variable DATABASE_URL is already used"},
		{"too many databases per app", "version: 2\napps:\n  a:\n    databases: [a, b, c, d, e]\ndatabases:\n  a: {type: postgres, env: A}\n", "at most 4 databases per app"},
		{"v1 rules in databases", "version: 2\ndatabases:\n  main: {type: mysql}\n", "type must be postgres or redis"},
		{"bad db name", "version: 2\ndatabases:\n  Main: {type: postgres}\n", "database name `Main` is not valid"},
		{"reserved db env", "version: 2\ndatabases:\n  m: {type: postgres, env: PORT}\n", "reserved"},
		{"database version not offered", "version: 2\ndatabases:\n  m: {type: postgres, version: 9}\n", "not offered"},
		{"too many databases", "version: 2\ndatabases:\n  a: {type: postgres, env: A}\n  b: {type: postgres, env: B}\n  c: {type: postgres, env: C}\n  d: {type: postgres, env: D}\n  e: {type: postgres, env: E}\n", "at most 4 databases"},
		{"alias", "version: 2\napps:\n  a: &x {port: 1}\n  b: *x\n", "anchors are not allowed"},
		{"alias only", "x: &y 1\nversion: *y\n", "anchors are not allowed"},
		{"merge key", "version: 2\napps:\n  a: {<<: {port: 1}}\n", "merge keys are not allowed"},
		{"tag", "version: 2\napps:\n  a: !!map {}\n", "explicit tags are not allowed"},
		{"custom tag", "version: 2\napps:\n  a:\n    port: !x 5\n", "explicit tags are not allowed"},
		{"complex key", "version: 2\n? [a]\n: b\n", "keys must be plain text"},
		{"long scalar", "version: 2\napps:\n  a:\n    health: /" + long + "\n", "longer than 128 bytes"},
		{"too deep", "version: 2\napps:\n  a:\n    databases: [[x]]\n", "nested deeper than 5 levels"},
		{"nul byte", "version: 2\n\x00", "not valid UTF-8"},
		{"bad utf8", "version: 2\n\xff\n", "not valid UTF-8"},
		{"too many nodes", "version: 2\napps:\n  a:\n    databases: [" + strings.Repeat("x,", 300) + "x]\n", "more than 256 values"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, ps := parseV2(tc.in)
			if len(ps) == 0 {
				t.Fatalf("accepted: %+v", spec)
			}
			if len(spec.Apps) != 0 || len(spec.Databases) != 0 {
				t.Fatal("spec returned with problems")
			}
			var all []string
			for _, p := range ps {
				all = append(all, p.String())
			}
			if !strings.Contains(strings.Join(all, "\n"), tc.want) {
				t.Fatalf("problems %q do not contain %q", all, tc.want)
			}
		})
	}
}

func nApps(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "  app%d:\n", i)
	}
	return b.String()
}

func TestV2EightAppsAllowed(t *testing.T) {
	s, ps := parseV2("version: 2\napps:\n" + nApps(8))
	if len(ps) != 0 || len(s.Apps) != 8 {
		t.Fatalf("apps=%d problems=%v", len(s.Apps), ps)
	}
}

func TestV2SizeLimits(t *testing.T) {
	pad := func(n int) string { return "version: 2\n#" + strings.Repeat("x", n-len("version: 2\n#")-1) + "\n" }
	if _, ps := parseV2(pad(MaxBytesV2)); len(ps) != 0 {
		t.Fatalf("exactly %d bytes refused: %v", MaxBytesV2, ps)
	}
	_, ps := parseV2(pad(MaxBytesV2 + 1))
	if len(ps) != 1 || !strings.Contains(ps[0].Msg, "larger than 16 KiB") {
		t.Fatalf("over the cap: %v", ps)
	}
	// Version 1 keeps its own 8 KiB cap.
	if _, ps := parse("version: 1\n#" + strings.Repeat("x", MaxBytes) + "\n"); len(ps) != 1 || !strings.Contains(ps[0].Msg, "larger than 8 KiB") {
		t.Fatalf("v1 cap changed: %v", ps)
	}
}

func TestV2BillionLaughs(t *testing.T) {
	var b strings.Builder
	b.WriteString("version: 2\nl0: &l0 [a, a, a, a, a, a, a, a, a]\n")
	for i := 1; i < 10; i++ {
		fmt.Fprintf(&b, "l%d: &l%d [*l%d, *l%d, *l%d, *l%d, *l%d, *l%d, *l%d, *l%d, *l%d]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
	}
	if _, ps := parseV2(b.String()); len(ps) == 0 {
		t.Fatal("accepted")
	}
}

func TestV2ProblemsCappedAndSorted(t *testing.T) {
	var b strings.Builder
	b.WriteString("version: 2\napps:\n")
	for i := 0; i < 8; i++ {
		fmt.Fprintf(&b, "  a%d:\n    port: 0\n    cpu: 1\n", i)
	}
	_, ps := parseV2(b.String())
	if len(ps) != MaxProblems {
		t.Fatalf("got %d problems, want the cap %d", len(ps), MaxProblems)
	}
	for i := 1; i < len(ps); i++ {
		if ps[i].Line < ps[i-1].Line {
			t.Fatal("not sorted by line")
		}
	}
}

func TestV2HostileStringsAreSanitised(t *testing.T) {
	_, ps := parseV2("version: 2\napps:\n  \"a`\\x01b\":\n")
	if len(ps) == 0 {
		t.Fatal("accepted")
	}
	for _, p := range ps {
		if strings.ContainsAny(p.Msg, "\x01") || strings.Count(p.Msg, "`")%2 != 0 {
			t.Fatalf("unsafe message %q", p.Msg)
		}
	}
}

func TestV2ReadErrorAndBoundedRead(t *testing.T) {
	if _, ps := ParseV2(errReader{}, off); len(ps) != 1 {
		t.Fatalf("%v", ps)
	}
	r := &countReader{}
	if _, ps := ParseV2(r, off); len(ps) == 0 || r.n > MaxBytesV2+1 {
		t.Fatalf("problems=%v read=%d", ps, r.n)
	}
}

type countReader struct{ n int }

func (r *countReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	r.n += len(p)
	return len(p), nil
}

// A version 2 file must never be accepted by the version 1 entry points, and
// each message must say it is not understood, so the build path fails safely.
func TestV1RefusesV2Files(t *testing.T) {
	for _, in := range []string{fullV2, "version: 2\n", "version: 2\ndatabases:\n  postgres: 18\n", "version: 2\napps:\n  a:\n"} {
		spec, ps := parse(in)
		if len(ps) == 0 {
			t.Fatalf("v1 parser accepted %q as %+v", in, spec)
		}
		if len(spec.Databases) != 0 {
			t.Fatal("spec returned with problems")
		}
		// A file that is too deep or too big for version 1 fails on that first;
		// either way it is refused.
		if in != fullV2 && !strings.Contains(ps[0].Msg, "newer than this Modulo understands") {
			t.Fatalf("first problem %q", ps[0].Msg)
		}
	}
}

func TestParseFileDispatch(t *testing.T) {
	f, ps := ParseFile(strings.NewReader(fullV2), off, FileName)
	if len(ps) != 0 || f.Version != 2 || f.V2 == nil || f.V1 != nil || len(f.V2.Apps) != 1 {
		t.Fatalf("v2: %+v %v", f, ps)
	}
	f, ps = ParseFile(strings.NewReader("version: 1\ndatabases:\n  redis:\n"), off, FileName)
	if len(ps) != 0 || f.Version != 1 || f.V1 == nil || f.V2 != nil || len(f.V1.Databases) != 1 {
		t.Fatalf("v1: %+v %v", f, ps)
	}
	f, ps = ParseFile(strings.NewReader(""), off, FileName)
	if len(ps) != 0 || f.V1 == nil || f.V1.Version != 1 {
		t.Fatalf("empty is the version 1 empty file: %+v %v", f, ps)
	}
	// Anything not version 2 gets the version 1 messages and limits, byte for byte.
	for _, in := range []string{"version: 3\n", "version: 1\napps:\n  a:\n", "- a\n", "databases:\n  x: 1\n", "version: 1\n#" + strings.Repeat("x", MaxBytes) + "\n"} {
		_, want := parse(in)
		_, got := ParseFile(strings.NewReader(in), off, FileName)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%q: ParseFile %v, Parse %v", in, got, want)
		}
	}
	// A version 2 file with a problem reports version 2 messages.
	if _, ps := ParseFile(strings.NewReader("version: 2\napps:\n  a:\n    env: {}\n"), off, FileName); len(ps) != 1 || !strings.Contains(ps[0].Msg, "Set them in the panel") {
		t.Fatalf("%v", ps)
	}
	// Over 8 KiB is fine for version 2 only.
	big := "version: 2\n#" + strings.Repeat("x", MaxBytes) + "\n"
	if f, ps := ParseFile(strings.NewReader(big), off, FileName); len(ps) != 0 || f.V2 == nil {
		t.Fatalf("%v", ps)
	}
	// A version 2 file with a duplicate version key is not read as version 1.
	if f, ps := ParseFile(strings.NewReader("version: 2\nversion: 1\n"), off, FileName); len(ps) == 0 {
		t.Fatalf("accepted %+v", f)
	}
}

func TestParseFileMessageNames(t *testing.T) {
	_, ps := ParseFile(strings.NewReader("version: 2\napps: 5\n"), off, "other.yml")
	if len(ps) == 0 || !strings.HasPrefix(ps[0].String(), "other.yml: ") {
		t.Fatalf("%v", ps)
	}
}

// The numbers in contracts and the parser are the same numbers.
func TestV2CapsMatchContracts(t *testing.T) {
	if MaxBytesV2 != contracts.ConfigMaxBytes || MaxApps != contracts.ConfigMaxApps || MaxDatabases != contracts.ConfigMaxDatabases ||
		maxDepthV2 != contracts.ConfigMaxDepth || maxNodesV2 != contracts.ConfigMaxNodes {
		t.Fatal("parser caps and contracts caps differ")
	}
	if maxCommandChars != contracts.ReleaseCommandMaxLen || minReleaseTimeout != contracts.ReleaseTimeoutMin ||
		maxReleaseTimeout != contracts.ReleaseTimeoutMax || DefaultReleaseTimeout != contracts.ReleaseTimeoutDefault {
		t.Fatal("parser release limits and contracts differ")
	}
	var got []string
	for _, k := range appKeyOrder {
		got = append(got, k)
	}
	if !reflect.DeepEqual(got, contracts.ManagedFields) {
		t.Fatalf("keys %v, contracts %v", got, contracts.ManagedFields)
	}
}

func FuzzParseV2(f *testing.F) {
	for _, s := range []string{
		"", "version: 2\n", fullV2, "version: 2\napps:\n  a:\n", "version: 2\napps:\n  a: &a {}\n  b: *a\n",
		"version: 2\napps:\n  a: {databases: [m]}\ndatabases:\n  m:\n", "version: 2\n<<: *x\n", "!!map {}\n",
		"version: 2\napps:\n\ta:\n", "? [a]\n: b\n", "version: 2\napps:\n  a: {root: ../x}\n",
		"version: 2\napps:\n  a: {release: npx prisma migrate deploy, release_timeout: 300, rollback: npx knex migrate:down}\n",
		"version: 2\napps:\n  a: {release: \"a\\nb\"}\n", "version: 2\napps:\n  a: {release: !!binary YQ==}\n", "version: 2\napps:\n  a: {release_timeout: 29}\n",
		"version: 2\napps:\n  a: {crates: [u]}\ncrates:\n  u: {quota_mb: 100, env_prefix: U_}\n", "version: 2\ncrates:\n  u: {quota_mb: 5}\n",
		"version: 2\ncrates:\n  \"a\\u202eb\": {}\n", "version: 2\ncrates: [a]\n",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		spec, ps := parseV2(s)
		if len(ps) > MaxProblems {
			t.Fatalf("%d problems", len(ps))
		}
		if len(ps) > 0 {
			if len(spec.Apps) != 0 || len(spec.Databases) != 0 {
				t.Fatal("spec returned with problems")
			}
			return
		}
		if spec.Version != 2 || len(spec.Apps) > MaxApps || len(spec.Databases) > MaxDatabases || len(spec.Crates) > MaxCrates {
			t.Fatalf("bad spec %+v", spec)
		}
		crateNames := map[string]bool{}
		for _, cr := range spec.Crates {
			if !crateSlugRe.MatchString(cr.Name) || !crateEnvPrefixRe.MatchString(cr.EnvPrefix) || cr.QuotaMB < 100 || cr.QuotaMB > 10240 ||
				strings.HasPrefix(cr.EnvPrefix, "MODULO_") {
				t.Fatalf("invalid crate %+v", cr)
			}
			crateNames[cr.Name] = true
		}
		dbs := map[string]bool{}
		for _, d := range spec.Databases {
			if !slugRe.MatchString(d.Name) || !envRe.MatchString(d.Env) || !off.has(d.Kind, d.Version) {
				t.Fatalf("invalid db %+v", d)
			}
			dbs[d.Name] = true
		}
		names := map[string]bool{}
		for _, a := range spec.Apps {
			if names[a.Name] || !appSlugRe.MatchString(a.Name) || len(a.Name) > 40 || strings.Contains(a.Name, "--") || appReserve[a.Name] || strings.HasPrefix(a.Name, "dbg-") {
				t.Fatalf("invalid app name %q", a.Name)
			}
			names[a.Name] = true
			for _, c := range []string{a.Release, a.Rollback} {
				if c != "" && (utf8.RuneCountInString(c) > 1024 || strings.IndexFunc(c, unicode.IsControl) >= 0 || strings.TrimSpace(c) == "") {
					t.Fatalf("bad command %q", c)
				}
			}
			if a.ReleaseTimeout < 30 || a.ReleaseTimeout > 1800 || (a.Wrote("release") && a.Release == "") || (a.Wrote("rollback") && a.Rollback == "") {
				t.Fatalf("bad release settings %+v", a)
			}
			if a.Port < 1 || a.Port > 65535 || a.HealthTimeout < 10 || a.HealthTimeout > 300 || a.Memory < 64 || a.Memory > 4096 || a.CPU < 100 || a.CPU > 4000 {
				t.Fatalf("out of range %+v", a)
			}
			if a.Root == "" || strings.HasPrefix(a.Root, "/") || strings.Contains(a.Root, "..") || a.Root != path.Clean(a.Root) || len(a.Root) > 128 {
				t.Fatalf("bad root %q", a.Root)
			}
			if a.Health != "" && (!strings.HasPrefix(a.Health, "/") || len(a.Health) >= 200 || strings.ContainsAny(a.Health, " \t\r\n`\x00")) {
				t.Fatalf("bad health %q", a.Health)
			}
			envs := map[string]bool{}
			for _, d := range a.Databases {
				if !dbs[d] {
					t.Fatalf("undeclared database %q", d)
				}
			}
			for _, d := range spec.Databases {
				for _, n := range a.Databases {
					if d.Name == n {
						if envs[d.Env] {
							t.Fatalf("env %s twice in app %s", d.Env, a.Name)
						}
						envs[d.Env] = true
					}
				}
			}
			last := -1
			for _, k := range a.Written {
				idx := -1
				for i, o := range appKeyOrder {
					if o == k {
						idx = i
					}
				}
				if idx <= last {
					t.Fatalf("Written %v out of order or unknown", a.Written)
				}
				last = idx
			}
			prefixes := map[string]bool{}
			for _, cn := range a.Crates {
				if !crateNames[cn] {
					t.Fatalf("undeclared crate %q", cn)
				}
				for _, cr := range spec.Crates {
					if cr.Name == cn {
						if prefixes[cr.EnvPrefix] {
							t.Fatalf("prefix %s twice in app %s", cr.EnvPrefix, a.Name)
						}
						prefixes[cr.EnvPrefix] = true
					}
				}
			}
			if a.Wrote(KeyCrates) != (a.Crates != nil) {
				t.Fatalf("crates written mismatch %+v", a)
			}
			if a.Wrote(KeyDatabases) != (a.Databases != nil) {
				t.Fatalf("databases written mismatch %+v", a)
			}
		}
	})
}
