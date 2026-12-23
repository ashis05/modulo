package configplan

import (
	"reflect"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/moduloyml"
	"github.com/ashis05/modulo/contracts"
)

func capp(name string, crates ...string) moduloyml.App {
	a := app(name, "crates")
	a.Crates = append([]string{}, crates...)
	return a
}

func cr(name string) moduloyml.Crate {
	return moduloyml.Crate{Name: name, QuotaMB: 5120, EnvPrefix: "S3_"}
}

func ctypes(p Plan) []string {
	var out []string
	for _, it := range p.Items {
		s := string(it.Type)
		if it.App != "" {
			s += ":" + it.App
		}
		if it.Crate != "" {
			s += "#" + it.Crate
		}
		out = append(out, s)
	}
	return out
}

func TestCratePlanOrderAndShape(t *testing.T) {
	spec := &moduloyml.SpecV2{
		Apps:   []moduloyml.App{capp("web", "uploads", "exports")},
		Crates: []moduloyml.Crate{cr("uploads"), {Name: "exports", QuotaMB: 2048, EnvPrefix: "EXPORTS_S3_", WroteQuota: true, WrotePrefix: true}},
	}
	p := Build(spec, connected())
	want := []string{"crate_create#exports", "crate_create#uploads", "app_create:web", "crate_link:web#exports", "crate_link:web#uploads", "app_deploy:web"}
	if got := ctypes(p); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	if p.Items[0].QuotaMB != 2048 || p.Items[1].QuotaMB != 5120 {
		t.Fatalf("quota %+v", p.Items[:2])
	}
	var link contracts.PlanItem
	for _, it := range p.Items {
		if it.Type == contracts.PlanCrateLink && it.Crate == "exports" {
			link = it
		}
	}
	if !strings.Contains(link.Message, "EXPORTS_S3_") {
		t.Fatalf("link message %q", link.Message)
	}
	// the app_create writes the crates key as a list of names
	for _, it := range p.Items {
		if it.Type == contracts.PlanAppCreate {
			if len(it.Fields) != 1 || it.Fields[0].Field != "crates" || it.Fields[0].To != "exports, uploads" {
				t.Fatalf("fields %+v", it.Fields)
			}
		}
	}
	// Same input, same hash; the plan carries no key or secret field by construction.
	if Build(spec, connected()).Hash("a") != p.Hash("a") {
		t.Fatal("not deterministic")
	}
}

func TestCrateExistingCrateKeepsPanelValues(t *testing.T) {
	st := connected(owned(stApp("web"), "crates"))
	st.Crates = []Crate{{Slug: "uploads", Status: "ready", QuotaMB: 1000}}
	st.CrateLinks = []CrateLink{{App: "web", Crate: "uploads", Prefix: "OLD_"}}
	c := moduloyml.Crate{Name: "uploads", QuotaMB: 2000, EnvPrefix: "NEW_", WroteQuota: true, WrotePrefix: true}
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "uploads")}, Crates: []moduloyml.Crate{c}}, st)
	if got := ctypes(p); !reflect.DeepEqual(got, []string{"note", "note", "app_deploy:web"}) {
		t.Fatalf("got %v", got)
	}
	if !strings.Contains(p.Items[0].Message+p.Items[1].Message, "panel's value stays") ||
		!strings.Contains(p.Items[0].Message+p.Items[1].Message, "does not change an existing link") {
		t.Fatalf("notes %+v", p.Items[:2])
	}
	if p.HasProblem() {
		t.Fatal(problems(p))
	}
	// A default (not written) differs silently.
	c = moduloyml.Crate{Name: "uploads", QuotaMB: 5120, EnvPrefix: "S3_"}
	p = Build(&moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "uploads")}, Crates: []moduloyml.Crate{c}}, st)
	if got := ctypes(p); !reflect.DeepEqual(got, []string{"app_deploy:web"}) {
		t.Fatalf("got %v", got)
	}
}

func TestCrateRemovalKeepsLinks(t *testing.T) {
	st := connected(owned(stApp("web"), "crates"))
	st.Crates = []Crate{{Slug: "a", Status: "ready", QuotaMB: 100}, {Slug: "b", Status: "ready", QuotaMB: 100}}
	st.CrateLinks = []CrateLink{{App: "web", Crate: "a", Prefix: "S3_"}, {App: "web", Crate: "b", Prefix: "B_"}}
	// The app stops listing b: a note only (no change item, no unlink), and the same
	// every time, so a member's push is never held for it.
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "a")}, Crates: []moduloyml.Crate{cr("a")}}, st)
	if got := ctypes(p); !reflect.DeepEqual(got, []string{"note", "app_deploy:web"}) {
		t.Fatalf("got %v", got)
	}
	if !strings.Contains(p.Items[0].Message, "`b`") {
		t.Fatalf("note %q", p.Items[0].Message)
	}
	// The file stops writing the key: the field is released, no link item at all.
	p = Build(&moduloyml.SpecV2{Apps: []moduloyml.App{app("web")}}, st)
	if got := ctypes(p); !reflect.DeepEqual(got, []string{"field_release:web", "app_deploy:web"}) {
		t.Fatalf("got %v", got)
	}
	if f := p.Items[0].Fields[0]; f.Field != "crates" || f.From != "a, b" {
		t.Fatalf("release %+v", f)
	}
	// The crate disappears from the file: nothing is planned for it (never deleted).
	p = Build(&moduloyml.SpecV2{Apps: []moduloyml.App{app("web")}}, connected(stApp("web")))
	for _, it := range p.Items {
		if strings.HasPrefix(string(it.Type), "crate_") {
			t.Fatalf("crate item %+v", it)
		}
	}
}

func TestCrateAdoptAndUpdateFields(t *testing.T) {
	// A crates key newly written by an owned app: app_update names the field, with no From.
	st := connected(owned(stApp("web"), "port"))
	st.Crates = []Crate{{Slug: "a", Status: "ready", QuotaMB: 100}}
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{func() moduloyml.App { a := capp("web", "a"); a.Written = []string{"port", "crates"}; return a }()}, Crates: []moduloyml.Crate{cr("a")}}, st)
	if got := ctypes(p); !reflect.DeepEqual(got, []string{"app_update:web", "crate_link:web#a", "app_deploy:web"}) {
		t.Fatalf("got %v", got)
	}
	if f := p.Items[0].Fields; len(f) != 1 || f[0].Field != "crates" || f[0].From != "" || f[0].To != "a" {
		t.Fatalf("fields %+v", f)
	}
	// Already managed and the link exists: nothing but the deploy.
	st = connected(owned(stApp("web"), "crates"))
	st.Crates = []Crate{{Slug: "a", Status: "ready", QuotaMB: 100}}
	st.CrateLinks = []CrateLink{{App: "web", Crate: "a", Prefix: "S3_"}}
	p = Build(&moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "a")}, Crates: []moduloyml.Crate{cr("a")}}, st)
	if got := ctypes(p); !reflect.DeepEqual(got, []string{"app_deploy:web"}) {
		t.Fatalf("got %v", got)
	}
}

func TestCrateProblems(t *testing.T) {
	two := func(name string) moduloyml.Crate { return cr(name) }
	cases := []struct {
		name  string
		spec  *moduloyml.SpecV2
		state State
		want  string
	}{
		{"deleting crate", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("a")}},
			State{Connected: true, Crates: []Crate{{Slug: "a", Status: "deleting"}}}, "being deleted"},
		{"error crate", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("a")}},
			State{Connected: true, Crates: []Crate{{Slug: "a", Status: "error"}}}, "error state"},
		{"project cap", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, CrateTotals: CrateTotals{Project: 5, Platform: 5}}, "limit is 5"},
		{"platform cap", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, CrateTotals: CrateTotals{Project: 1, Platform: 12}}, "platform crate limit"},
		{"budget", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, CrateTotals: CrateTotals{Project: 1, Platform: 2, QuotaMB: 25600 - 100}}, "storage budget"},
		{"per build", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("n1"), two("n2"), two("n3")}},
			State{Connected: true}, "3 new crates at once"},
		{"per day", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, CrateTotals: CrateTotals{YmlLast24h: 4}}, "last 24 hours"},
		{"link cap", &moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "n1")}, Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, CrateTotals: CrateTotals{Links: 20}}, "crate links in the project"},
		{"prefix used by another link", &moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "n1")}, Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "crates")}, Crates: []Crate{{Slug: "old", Status: "ready"}},
				CrateLinks: []CrateLink{{App: "web", Crate: "old", Prefix: "S3_"}}}, "prefix S3_ is already used by the link to crate `old`"},
		{"env var exists", &moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "n1")}, Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "crates")}, EnvKeys: []EnvKey{{Key: "S3_BUCKET"}}}, "S3_BUCKET already exists"},
		{"app env var exists", &moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "n1")}, Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "crates")}, EnvKeys: []EnvKey{{App: "web", Key: "S3_REGION"}}}, "S3_REGION already exists"},
		{"database link env", &moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "n1")}, Crates: []moduloyml.Crate{two("n1")}},
			State{Connected: true, Apps: []App{owned(stApp("web"), "crates")}, Links: []Link{{App: "web", Database: "d", Env: "S3_ENDPOINT"}}}, "database link already sets S3_ENDPOINT"},
		{"undeclared", &moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "nope")}}, State{Connected: true}, "not declared"},
		{"reserved crate", &moduloyml.SpecV2{Crates: []moduloyml.Crate{two("modulo-x")}}, State{Connected: true}, "is reserved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := Build(tc.spec, tc.state)
			if !p.HasProblem() || !strings.Contains(problems(p), tc.want) {
				t.Fatalf("problems %q, items %v", problems(p), ctypes(p))
			}
		})
	}
	// Another project's app has the same prefix: no clash (links are per project).
	p := Build(&moduloyml.SpecV2{Apps: []moduloyml.App{capp("web", "n1")}, Crates: []moduloyml.Crate{two("n1")}}, connected())
	if p.HasProblem() {
		t.Fatal(problems(p))
	}
}

func TestCrateNoSpecNoCrateItems(t *testing.T) {
	st := connected(stApp("web"))
	st.Crates = []Crate{{Slug: "a", Status: "ready"}}
	for _, it := range Build(nil, st).Items {
		if strings.HasPrefix(string(it.Type), "crate_") {
			t.Fatal(it)
		}
	}
}

// Shuffling state rows never changes the plan.
func TestCratePlanIgnoresStateOrder(t *testing.T) {
	st := connected(owned(stApp("a"), "crates"), owned(stApp("b"), "crates"))
	st.Crates = []Crate{{Slug: "x", Status: "ready"}, {Slug: "y", Status: "ready"}}
	st.CrateLinks = []CrateLink{{App: "a", Crate: "x", Prefix: "S3_"}, {App: "a", Crate: "y", Prefix: "Y_"}, {App: "b", Crate: "x", Prefix: "S3_"}}
	spec := &moduloyml.SpecV2{Apps: []moduloyml.App{capp("a", "x"), capp("b")}, Crates: []moduloyml.Crate{cr("x")}}
	want := Build(spec, st).Hash("c")
	rev := st
	rev.Crates = []Crate{st.Crates[1], st.Crates[0]}
	rev.CrateLinks = []CrateLink{st.CrateLinks[2], st.CrateLinks[1], st.CrateLinks[0]}
	if Build(spec, rev).Hash("c") != want {
		t.Fatal("order changed the plan")
	}
}
