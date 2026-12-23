package configplan

import (
	"encoding/json"
	"math/rand"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/ashis05/modulo/contracts"
)

func app(name string, written ...string) moduloyml.App {
	return moduloyml.App{Name: name, Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true, ReleaseTimeout: 600, Written: written}
}

func stApp(slug string) App {
	return App{Slug: slug, Active: true, Root: ".", Port: 8080, HealthTimeout: 60, Memory: 256, CPU: 500, ReadOnly: true, ReleaseTimeout: 600}
}

func owned(a App, managed ...string) App { a.Owned = true; a.Managed = managed; return a }

func connected(apps ...App) State { return State{Connected: true, Apps: apps} }

func types(p Plan) []string {
	var out []string
	for _, it := range p.Items {
		s := string(it.Type)
		if it.App != "" {
			s += ":" + it.App
		}
		if it.Database != "" {
			s += "/" + it.Database
		}
		out = append(out, s)
	}
	return out
}

func has(p Plan, want string) bool {
	for _, s := range types(p) {
		if s == want {
			return true
		}
	}
	return false
}

func problems(p Plan) string { return strings.Join(p.Problems(), " | ") }

func TestChangeList(t *testing.T) {
	pg := moduloyml.DB{Name: "main", Kind: "postgres", Version: 18, Env: "DATABASE_URL"}
	cases := []struct {
		name  string
		spec  *moduloyml.SpecV2
		state State
		want  []string // exact ordered types
	}{
		{"app only in file is created and deployed",
			&moduloyml.SpecV2{Apps: []moduloyml.App{app("web")}}, connected(),
			[]string{"app_create:web", "app_deploy:web"}},
		{"same slug, project, repo and branch, not owned: adopt",
			&moduloyml.SpecV2{Apps: []moduloyml.App{app("web", "port")}}, connected(stApp("web")),
			[]string{"app_adopt:web", "app_deploy:web"}},
		{"owned and unchanged: only deploy",
			&moduloyml.SpecV2{Apps: []moduloyml.App{app("web", "port")}}, connected(owned(stApp("web"), "port")),
			[]string{"app_deploy:web"}},
		{"written field differs: update",
			&moduloyml.SpecV2{Apps: []moduloyml.App{func() moduloyml.App { a := app("web", "port"); a.Port = 9000; return a }()}},
			connected(owned(stApp("web"), "port")),
			[]string{"app_update:web", "app_deploy:web"}},
		{"key no longer written: field_release",
			&moduloyml.SpecV2{Apps: []moduloyml.App{app("web", "port")}}, connected(owned(stApp("web"), "port", "memory")),
			[]string{"field_release:web", "app_deploy:web"}},
		{"owned app gone from file: remove, and not deployed",
			&moduloyml.SpecV2{Apps: []moduloyml.App{app("web")}}, connected(stApp("web"), owned(stApp("old"), "port")),
			[]string{"app_adopt:web", "app_remove:old", "app_deploy:web"}},
		{"app not owned and gone from file: kept and deployed",
			&moduloyml.SpecV2{}, connected(stApp("manual")),
			[]string{"app_deploy:manual"}},
		{"new database, new link",
			&moduloyml.SpecV2{Apps: []moduloyml.App{func() moduloyml.App { a := app("web", "databases"); a.Databases = []string{"main"}; return a }()},
				Databases: []moduloyml.DB{pg}}, connected(),
			[]string{"database_create/main", "app_create:web", "database_link:web/main", "app_deploy:web"}},
		{"existing database, link missing",
			&moduloyml.SpecV2{Apps: []moduloyml.App{func() moduloyml.App { a := app("web", "databases"); a.Databases = []string{"main"}; return a }()},
				Databases: []moduloyml.DB{pg}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "databases")}, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "ready"}}},
			[]string{"database_link:web/main", "app_deploy:web"}},
		{"link already there: nothing",
			&moduloyml.SpecV2{Apps: []moduloyml.App{func() moduloyml.App { a := app("web", "databases"); a.Databases = []string{"main"}; return a }()},
				Databases: []moduloyml.DB{pg}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "databases")}, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "ready"}},
				Links: []Link{{App: "web", Database: "main", Env: "DATABASE_URL", Owned: true}}},
			[]string{"app_deploy:web"}},
		{"link no longer declared: link_release",
			&moduloyml.SpecV2{Apps: []moduloyml.App{func() moduloyml.App { a := app("web", "databases"); a.Databases = []string{}; return a }()}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "databases")}, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "ready"}},
				Links: []Link{{App: "web", Database: "main", Env: "DATABASE_URL", Owned: true}}},
			[]string{"link_release:web/main", "app_deploy:web"}},
		{"panel-made link not declared is left alone",
			&moduloyml.SpecV2{Apps: []moduloyml.App{func() moduloyml.App { a := app("web", "databases"); a.Databases = []string{}; return a }()}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "databases")}, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "ready"}},
				Links: []Link{{App: "web", Database: "main", Env: "DATABASE_URL"}}},
			[]string{"app_deploy:web"}},
		{"database version differs: note",
			&moduloyml.SpecV2{Databases: []moduloyml.DB{{Name: "main", Kind: "postgres", Version: 17, Env: "DATABASE_URL"}}},
			State{Connected: true, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "ready"}}},
			[]string{"note"}},
		{"file missing: note, apps still deploy, nothing removed",
			nil, connected(owned(stApp("web"), "port")),
			[]string{"note", "app_deploy:web"}},
		{"version 1 file: note, apps deploy",
			nil, State{Connected: true, FileVersion1: true, Apps: []App{stApp("web")}},
			[]string{"note", "app_deploy:web"}},
		{"not connected: only deploys, no note",
			nil, State{Apps: []App{stApp("b"), stApp("a")}},
			[]string{"app_deploy:a", "app_deploy:b"}},
		{"apps being deleted are not deployed",
			nil, State{Apps: []App{func() App { a := stApp("a"); a.Active = false; return a }()}},
			nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Build(c.spec, c.state)
			if p.HasProblem() {
				t.Fatalf("unexpected problem: %s", problems(p))
			}
			if got := types(p); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("items\n got %v\nwant %v", got, c.want)
			}
		})
	}
}

func TestProblems(t *testing.T) {
	pg := moduloyml.DB{Name: "main", Kind: "postgres", Version: 18, Env: "DATABASE_URL"}
	withDB := func(a moduloyml.App) moduloyml.App {
		a.Databases = []string{"main"}
		a.Written = []string{"databases"}
		return a
	}
	ready := Database{Slug: "main", Kind: "postgres", Version: "18", Status: "ready"}
	cases := []struct {
		name    string
		spec    *moduloyml.SpecV2
		state   State
		contain string
	}{
		{"name taken elsewhere", &moduloyml.SpecV2{Apps: []moduloyml.App{app("web")}},
			State{Connected: true, TakenSlugs: []string{"web"}}, "already taken"},
		{"name taken by an app being deleted", &moduloyml.SpecV2{Apps: []moduloyml.App{app("web")}},
			connected(func() App { a := stApp("web"); a.Active = false; return a }()), "already taken"},
		{"reserved app name", &moduloyml.SpecV2{Apps: []moduloyml.App{app("modulo")}}, connected(), "reserved"},
		{"reserved app name s3", &moduloyml.SpecV2{Apps: []moduloyml.App{app("s3")}}, connected(), "reserved"},
		{"gateway prefix", &moduloyml.SpecV2{Apps: []moduloyml.App{app("dbg-abc")}}, connected(), "reserved"},
		{"reserved database name", &moduloyml.SpecV2{Databases: []moduloyml.DB{{Name: "modulo-x", Kind: "postgres", Version: 18, Env: "X"}}}, connected(), "reserved"},
		{"database kind differs", &moduloyml.SpecV2{Databases: []moduloyml.DB{{Name: "main", Kind: "redis", Version: 8, Env: "REDIS_URL"}}},
			State{Connected: true, Databases: []Database{ready}}, "already exists as Postgres"},
		{"database being deleted", &moduloyml.SpecV2{Databases: []moduloyml.DB{pg}},
			State{Connected: true, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "deleting"}}}, "being deleted"},
		{"database in error", &moduloyml.SpecV2{Databases: []moduloyml.DB{pg}},
			State{Connected: true, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "error"}}}, "error state"},
		{"project database cap", &moduloyml.SpecV2{Databases: []moduloyml.DB{pg}},
			State{Connected: true, Totals: Totals{Project: 4, Platform: 4}}, "limit is 4"},
		{"platform database cap", &moduloyml.SpecV2{Databases: []moduloyml.DB{pg}},
			State{Connected: true, Totals: Totals{Project: 1, Platform: 12}}, "platform database limit"},
		{"disk budget", &moduloyml.SpecV2{Databases: []moduloyml.DB{pg}},
			State{Connected: true, Totals: Totals{DiskMB: contracts.DatabaseDiskBudgetMB}}, "disk budget"},
		{"memory budget", &moduloyml.SpecV2{Databases: []moduloyml.DB{pg}},
			State{Connected: true, Totals: Totals{MemoryMB: contracts.DatabaseMemoryBudgetMB}}, "memory budget"},
		{"too many new databases at once", &moduloyml.SpecV2{Databases: []moduloyml.DB{
			{Name: "a", Kind: "redis", Version: 8, Env: "A"}, {Name: "b", Kind: "redis", Version: 8, Env: "B"}, {Name: "c", Kind: "redis", Version: 8, Env: "C"}}},
			connected(), "at once"},
		{"per day cap", &moduloyml.SpecV2{Databases: []moduloyml.DB{pg}},
			State{Connected: true, Totals: Totals{YmlLast24h: 4}}, "last 24 hours"},
		{"env var already exists (project level)", &moduloyml.SpecV2{Apps: []moduloyml.App{withDB(app("web"))}, Databases: []moduloyml.DB{pg}},
			State{Connected: true, Databases: []Database{ready}, EnvKeys: []EnvKey{{Key: "DATABASE_URL"}}}, "already exists"},
		{"env var already exists (this app)", &moduloyml.SpecV2{Apps: []moduloyml.App{withDB(app("web"))}, Databases: []moduloyml.DB{pg}},
			State{Connected: true, Apps: []App{stApp("web")}, Databases: []Database{ready}, EnvKeys: []EnvKey{{App: "web", Key: "DATABASE_URL"}}}, "already exists"},
		{"env clash with another link", &moduloyml.SpecV2{Apps: []moduloyml.App{withDB(app("web"))}, Databases: []moduloyml.DB{pg}},
			State{Connected: true, Apps: []App{stApp("web")}, Databases: []Database{ready, {Slug: "other", Kind: "postgres", Version: "18", Status: "ready"}},
				Links: []Link{{App: "web", Database: "other", Env: "DATABASE_URL"}}}, "already set by the link"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := Build(c.spec, c.state)
			if !p.HasProblem() || !strings.Contains(problems(p), c.contain) {
				t.Fatalf("want problem containing %q, got %q (%v)", c.contain, problems(p), types(p))
			}
			if p.Items[0].Type != contracts.PlanProblem {
				t.Fatalf("problems come first: %v", types(p))
			}
		})
	}
}

func TestEnvVarOfAnotherAppIsNotAClash(t *testing.T) {
	pg := moduloyml.DB{Name: "main", Kind: "postgres", Version: 18, Env: "DATABASE_URL"}
	a := app("web", "databases")
	a.Databases = []string{"main"}
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{a}, Databases: []moduloyml.DB{pg}},
		State{Connected: true, Apps: []App{stApp("web")}, Databases: []Database{{Slug: "main", Kind: "postgres", Version: "18", Status: "ready"}},
			EnvKeys: []EnvKey{{App: "other", Key: "DATABASE_URL"}}})
	if p.HasProblem() {
		t.Fatal(problems(p))
	}
}

func TestNameTakenNeverSaysWhere(t *testing.T) {
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{app("web")}},
		State{Connected: true, TakenSlugs: []string{"web"}})
	msg := problems(p)
	for _, bad := range []string{"project", "repo", "branch", "elsewhere", "used by"} {
		if strings.Contains(strings.ToLower(msg), bad) {
			t.Fatalf("message %q mentions %q", msg, bad)
		}
	}
}

func TestAdoptShowsFromAndTo(t *testing.T) {
	a := app("web", "port")
	a.Port = 9000
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{a}}, connected(stApp("web")))
	f := p.Items[0].Fields
	if len(f) != 1 || f[0] != (contracts.PlanFieldChange{Field: "port", From: "8080", To: "9000"}) {
		t.Fatalf("fields %+v", f)
	}
}

func TestNewlyWrittenSameValueTakesOwnership(t *testing.T) {
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{app("web", "port")}}, connected(owned(stApp("web"))))
	if !has(p, "app_update:web") {
		t.Fatalf("%v", types(p))
	}
}

func TestPlanTooLarge(t *testing.T) {
	var apps []App
	for i := 0; i < contracts.MaxPlanItems+5; i++ {
		apps = append(apps, stApp("a"+string(rune('a'+i%26))+strings.Repeat("x", i/26)))
	}
	p := Build(nil, State{Apps: apps})
	if len(p.Items) != 1 || p.Items[0].Type != contracts.PlanProblem {
		t.Fatalf("want one problem, got %d items", len(p.Items))
	}
}

func bigCase() (*moduloyml.SpecV2, State) {
	a := app("web", "port", "databases")
	a.Port = 9000
	a.Databases = []string{"main", "cache"}
	b := app("backend", "memory")
	b.Memory = 512
	spec := &moduloyml.SpecV2{
		Apps: []moduloyml.App{a, b, app("new")},
		Databases: []moduloyml.DB{
			{Name: "main", Kind: "postgres", Version: 18, Env: "DATABASE_URL"},
			{Name: "cache", Kind: "redis", Version: 8, Env: "REDIS_URL"},
		},
	}
	st := State{
		Connected:  true,
		Apps:       []App{owned(stApp("web"), "port"), stApp("backend"), owned(stApp("gone"), "port"), stApp("manual")},
		Databases:  []Database{{Slug: "main", Kind: "postgres", Version: "17", Status: "ready"}, {Slug: "zzz", Kind: "redis", Version: "8", Status: "ready"}},
		Links:      []Link{{App: "web", Database: "zzz", Env: "Z_URL", Owned: true}, {App: "manual", Database: "main", Env: "DATABASE_URL"}},
		EnvKeys:    []EnvKey{{Key: "A"}, {App: "web", Key: "B"}},
		TakenSlugs: []string{"x", "y"},
	}
	return spec, st
}

func TestDeterministicUnderShuffledState(t *testing.T) {
	spec, st := bigCase()
	base := Build(spec, st)
	if base.HasProblem() {
		t.Fatal(problems(base))
	}
	want := base.Hash(strings.Repeat("a", 40))
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 200; i++ {
		s := st
		s.Apps = append([]App(nil), st.Apps...)
		s.Databases = append([]Database(nil), st.Databases...)
		s.Links = append([]Link(nil), st.Links...)
		s.EnvKeys = append([]EnvKey(nil), st.EnvKeys...)
		s.TakenSlugs = append([]string(nil), st.TakenSlugs...)
		r.Shuffle(len(s.Apps), func(i, j int) { s.Apps[i], s.Apps[j] = s.Apps[j], s.Apps[i] })
		r.Shuffle(len(s.Databases), func(i, j int) { s.Databases[i], s.Databases[j] = s.Databases[j], s.Databases[i] })
		r.Shuffle(len(s.Links), func(i, j int) { s.Links[i], s.Links[j] = s.Links[j], s.Links[i] })
		r.Shuffle(len(s.EnvKeys), func(i, j int) { s.EnvKeys[i], s.EnvKeys[j] = s.EnvKeys[j], s.EnvKeys[i] })
		r.Shuffle(len(s.TakenSlugs), func(i, j int) { s.TakenSlugs[i], s.TakenSlugs[j] = s.TakenSlugs[j], s.TakenSlugs[i] })
		sp := *spec
		sp.Apps = append([]moduloyml.App(nil), spec.Apps...)
		sp.Databases = append([]moduloyml.DB(nil), spec.Databases...)
		r.Shuffle(len(sp.Apps), func(i, j int) { sp.Apps[i], sp.Apps[j] = sp.Apps[j], sp.Apps[i] })
		r.Shuffle(len(sp.Databases), func(i, j int) { sp.Databases[i], sp.Databases[j] = sp.Databases[j], sp.Databases[i] })
		p := Build(&sp, s)
		if !reflect.DeepEqual(p, base) || p.Hash(strings.Repeat("a", 40)) != want {
			t.Fatalf("round %d: plan differs\n got %v\nwant %v", i, types(p), types(base))
		}
	}
}

func TestBuildDoesNotMutateInput(t *testing.T) {
	spec, st := bigCase()
	before, _ := json.Marshal(st)
	Build(spec, st)
	after, _ := json.Marshal(st)
	if string(before) != string(after) {
		t.Fatal("state was changed")
	}
}

func TestHash(t *testing.T) {
	p := Build(nil, State{Apps: []App{stApp("a")}})
	sha := strings.Repeat("c", 40)
	h := p.Hash(sha)
	if len(h) != 64 || h != strings.ToLower(h) {
		t.Fatalf("hash %q", h)
	}
	if h != p.Hash(sha) {
		t.Fatal("not stable")
	}
	if h == p.Hash(strings.Repeat("d", 40)) {
		t.Fatal("commit is not in the hash")
	}
	if h == Build(nil, State{Apps: []App{stApp("b")}}).Hash(sha) {
		t.Fatal("items are not in the hash")
	}
	if string(Plan{}.JSON()) != "[]" {
		t.Fatalf("empty plan JSON %s", Plan{}.JSON())
	}
}

func TestAppRequestHashVector(t *testing.T) {
	raw, err := os.ReadFile("../../../contracts/testdata/change_request_hash.json")
	if err != nil {
		t.Fatal(err)
	}
	var generic []map[string]string
	if err := json.Unmarshal(raw, &generic); err != nil || len(generic) == 0 {
		t.Fatalf("vector: %v", err)
	}
	for _, g := range generic {
		if len(g) != 6 {
			t.Fatalf("keys: %v", g)
		}
		got := AppRequestHash(g["kind"], g["project_id"], g["app_id"], g["commit_sha"], g["source_deployment_id"])
		if got != g["hash"] {
			t.Fatalf("%v: got %s", g, got)
		}
	}
}

// release, release_timeout and rollback are planned like every field.
func TestReleaseFields(t *testing.T) {
	withRelease := func(a moduloyml.App, cmd string, timeout int, back string) moduloyml.App {
		a.Release, a.ReleaseTimeout, a.Rollback = cmd, timeout, back
		return a
	}
	fa := withRelease(app("web", "release", "release_timeout", "rollback"), "npx prisma migrate deploy", 300, "npx knex migrate:down")
	spec := &moduloyml.SpecV2{Apps: []moduloyml.App{fa}}

	t.Run("added to an owned app", func(t *testing.T) {
		p := Build(spec, connected(owned(stApp("web"))))
		if got := types(p); !reflect.DeepEqual(got, []string{"app_update:web", "app_deploy:web"}) {
			t.Fatalf("%v", got)
		}
		want := []contracts.PlanFieldChange{
			{Field: "release", From: "", To: "npx prisma migrate deploy"},
			{Field: "release_timeout", From: "600", To: "300"},
			{Field: "rollback", From: "", To: "npx knex migrate:down"},
		}
		if !reflect.DeepEqual(p.Items[0].Fields, want) {
			t.Fatalf("fields %+v", p.Items[0].Fields)
		}
	})
	t.Run("created with the file", func(t *testing.T) {
		p := Build(spec, connected())
		if p.Items[0].Type != contracts.PlanAppCreate || len(p.Items[0].Fields) != 3 || p.Items[0].Fields[0].To != "npx prisma migrate deploy" {
			t.Fatalf("%+v", p.Items)
		}
	})
	t.Run("adopted shows the current value", func(t *testing.T) {
		cur := stApp("web")
		cur.Release, cur.ReleaseTimeout = "old command", 90
		p := Build(spec, connected(cur))
		if p.Items[0].Type != contracts.PlanAppAdopt {
			t.Fatalf("%v", types(p))
		}
		if f := p.Items[0].Fields[0]; f != (contracts.PlanFieldChange{Field: "release", From: "old command", To: "npx prisma migrate deploy"}) {
			t.Fatalf("%+v", f)
		}
		if f := p.Items[0].Fields[1]; f.From != "90" || f.To != "300" {
			t.Fatalf("%+v", f)
		}
	})
	t.Run("changed", func(t *testing.T) {
		cur := owned(stApp("web"), "release", "release_timeout", "rollback")
		cur.Release, cur.ReleaseTimeout, cur.Rollback = "npx prisma migrate deploy", 300, "old rollback"
		p := Build(spec, connected(cur))
		if got := types(p); !reflect.DeepEqual(got, []string{"app_update:web", "app_deploy:web"}) {
			t.Fatalf("%v", got)
		}
		if f := p.Items[0].Fields; len(f) != 1 || f[0] != (contracts.PlanFieldChange{Field: "rollback", From: "old rollback", To: "npx knex migrate:down"}) {
			t.Fatalf("fields %+v", f)
		}
	})
	t.Run("unchanged", func(t *testing.T) {
		cur := owned(stApp("web"), "release", "release_timeout", "rollback")
		cur.Release, cur.ReleaseTimeout, cur.Rollback = "npx prisma migrate deploy", 300, "npx knex migrate:down"
		p := Build(spec, connected(cur))
		if got := types(p); !reflect.DeepEqual(got, []string{"app_deploy:web"}) {
			t.Fatalf("%v", got)
		}
	})
	t.Run("removed from the file: field_release, value stays", func(t *testing.T) {
		cur := owned(stApp("web"), "port", "release", "rollback")
		cur.Release, cur.Rollback = "npx prisma migrate deploy", "npx knex migrate:down"
		p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{app("web", "port")}}, connected(cur))
		if got := types(p); !reflect.DeepEqual(got, []string{"field_release:web", "app_deploy:web"}) {
			t.Fatalf("%v", got)
		}
		want := []contracts.PlanFieldChange{
			{Field: "release", From: "npx prisma migrate deploy"},
			{Field: "rollback", From: "npx knex migrate:down"},
		}
		if !reflect.DeepEqual(p.Items[0].Fields, want) {
			t.Fatalf("fields %+v", p.Items[0].Fields)
		}
	})
	t.Run("a key not written is not compared", func(t *testing.T) {
		cur := owned(stApp("web"), "port")
		cur.Release = "set in the panel"
		p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{app("web", "port")}}, connected(cur))
		if got := types(p); !reflect.DeepEqual(got, []string{"app_deploy:web"}) {
			t.Fatalf("%v", got)
		}
	})
	t.Run("hash is stable and sees the command", func(t *testing.T) {
		sha := strings.Repeat("a", 40)
		st := connected(owned(stApp("web")))
		h := Build(spec, st).Hash(sha)
		if h != Build(spec, st).Hash(sha) {
			t.Fatal("not stable")
		}
		other := *spec
		other.Apps = []moduloyml.App{withRelease(fa, "a different command", 300, "npx knex migrate:down")}
		if h == Build(&other, st).Hash(sha) {
			t.Fatal("the command is not in the hash")
		}
	})
	t.Run("a deploy is still only an app_deploy item", func(t *testing.T) {
		// A change to the release keys redeploys the app: no new item type, and
		// nothing marks it as a rebuild (only a push builds, always).
		p := Build(spec, connected(owned(stApp("web"))))
		for _, it := range p.Items {
			if it.Type != contracts.PlanAppUpdate && it.Type != contracts.PlanAppDeploy {
				t.Fatalf("unexpected %s", it.Type)
			}
		}
	})
}
