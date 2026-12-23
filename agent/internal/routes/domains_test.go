package routes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func newDW(t *testing.T) (*DomainWriter, string) {
	t.Helper()
	dir := t.TempDir()
	w, err := NewDomains(dir, "platform.test", "{app}-app.{zone}")
	if err != nil {
		t.Fatal(err)
	}
	return w, dir
}

func TestDomainRuleText(t *testing.T) {
	w, _ := newDW(t)
	body, err := w.Render("web", []Host{{Name: "www.example.com"}, {Name: "a.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	if !strings.Contains(s, "Host(`a.example.com`) || Host(`www.example.com`)") {
		t.Fatalf("exact rule: %s", s)
	}
	if !strings.Contains(s, "app-web@file") || !strings.Contains(s, "priority: 10") {
		t.Fatalf("service or priority: %s", s)
	}
	body, err = w.Render("web", []Host{{Name: "example.dev", Wildcard: true}, {Name: "x.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		HTTP struct {
			Routers map[string]struct {
				Rule     string `yaml:"rule"`
				Priority int    `yaml:"priority"`
				Service  string `yaml:"service"`
			} `yaml:"routers"`
		} `yaml:"http"`
	}
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	wc := doc.HTTP.Routers["dom-web-wc"]
	if wc.Rule != "HostRegexp(`^[^.]+\\.example\\.dev$`)" || wc.Priority != 5 || wc.Service != "app-web@file" {
		t.Fatalf("wildcard router: %+v", wc)
	}
	if ex := doc.HTTP.Routers["dom-web"]; ex.Rule != "Host(`x.example.com`)" || ex.Priority <= wc.Priority {
		t.Fatalf("exact router: %+v", ex)
	}
}

func TestDomainRefusesBadHostnames(t *testing.T) {
	w, _ := newDW(t)
	for _, h := range []Host{
		{Name: "platform.test"}, {Name: "app.platform.test"}, {Name: "x.platform.test", Wildcard: true},
		{Name: "a`) || Host(`platform.test"}, {Name: "a b.example.com"}, {Name: "*.example.com"},
		{Name: "example"}, {Name: "A.example.com"}, {Name: "1.2.3.4"}, {Name: ""},
	} {
		if _, err := w.Render("web", []Host{h}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: want ErrInvalid, got %v", h, err)
		}
	}
	if _, err := w.Render("Bad Slug", []Host{{Name: "a.example.com"}}); !errors.Is(err, ErrInvalid) {
		t.Errorf("slug: %v", err)
	}
}

func TestDomainWriteListRemove(t *testing.T) {
	w, dir := newDW(t)
	ctx := context.Background()
	if err := w.WriteDomains(ctx, "web", []Host{{Name: "a.example.com"}}); err != nil {
		t.Fatal(err)
	}
	// Other files in the directory are not ours.
	_ = os.WriteFile(filepath.Join(dir, "app-web.yml"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "panel.yml"), []byte("x"), 0o644)
	got, _ := w.ListDomainFiles(ctx)
	if len(got) != 1 || got[0] != "web" {
		t.Fatalf("list: %v", got)
	}
	if fi, _ := os.Stat(filepath.Join(dir, "dom-web.yml")); fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", fi.Mode())
	}
	// An empty list removes the file; so does Remove; a missing file is fine.
	if err := w.WriteDomains(ctx, "web", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dom-web.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("file still there")
	}
	if err := w.RemoveDomains(ctx, "web"); err != nil {
		t.Fatal(err)
	}
}

func TestDomainWriteIsAtomic(t *testing.T) {
	w, dir := newDW(t)
	ctx := context.Background()
	if err := w.WriteDomains(ctx, "web", []Host{{Name: "a.example.com"}}); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "dom-web.yml"))
	w.beforeRename = func() error { return errors.New("crash") }
	if err := w.WriteDomains(ctx, "web", []Host{{Name: "b.example.com"}}); err == nil {
		t.Fatal("want the crash")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "dom-web.yml"))
	if string(before) != string(after) {
		t.Fatal("the old file changed")
	}
	if _, err := os.Stat(filepath.Join(dir, "dom-web.yml.tmp")); err == nil {
		t.Fatal("temp file left behind")
	}
}

// A deploy rewrites app-<slug>.yml only. The dom file names the service
// app-<slug>@file, so it follows whatever container the app file points at.
func TestDomainRouteFollowsTheAppService(t *testing.T) {
	dir := t.TempDir()
	app, _ := New(dir, "platform.test", "{app}-app.{zone}")
	dom, _ := NewDomains(dir, "platform.test", "{app}-app.{zone}")
	ctx := context.Background()
	if err := app.Write(ctx, "web", "modulo-web-aaaa", 3000); err != nil {
		t.Fatal(err)
	}
	if err := dom.WriteDomains(ctx, "web", []Host{{Name: "a.example.com"}}); err != nil {
		t.Fatal(err)
	}
	domBefore, _ := os.ReadFile(filepath.Join(dir, "dom-web.yml"))
	if err := app.Write(ctx, "web", "modulo-web-bbbb", 3000); err != nil { // a redeploy or promote
		t.Fatal(err)
	}
	domAfter, _ := os.ReadFile(filepath.Join(dir, "dom-web.yml"))
	if string(domBefore) != string(domAfter) {
		t.Fatal("a deploy changed the dom file")
	}
	appBody, _ := os.ReadFile(filepath.Join(dir, "app-web.yml"))
	if !strings.Contains(string(appBody), "modulo-web-bbbb") || !strings.Contains(string(appBody), "app-web:") {
		t.Fatalf("app file: %s", appBody)
	}
	// The app route lister is unaffected by dom files.
	rs, _ := app.List(ctx)
	if len(rs) != 1 || rs[0].AppSlug != "web" {
		t.Fatalf("app list: %+v", rs)
	}
}

type domDoc struct {
	HTTP struct {
		Routers map[string]struct {
			Rule        string   `yaml:"rule"`
			Priority    int      `yaml:"priority"`
			Service     string   `yaml:"service"`
			Middlewares []string `yaml:"middlewares"`
		} `yaml:"routers"`
		Middlewares map[string]struct {
			RedirectScheme struct {
				Scheme    string `yaml:"scheme"`
				Permanent bool   `yaml:"permanent"`
			} `yaml:"redirectScheme"`
		} `yaml:"middlewares"`
	} `yaml:"http"`
}

func TestDomainHTTPSRedirectRouters(t *testing.T) {
	w, _ := newDW(t)
	body, err := w.Render("web", []Host{{Name: "x.example.com"}, {Name: "example.dev", Wildcard: true}})
	if err != nil {
		t.Fatal(err)
	}
	var doc domDoc
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	mw := doc.HTTP.Middlewares["dom-web-redir"]
	if mw.RedirectScheme.Scheme != "https" || !mw.RedirectScheme.Permanent {
		t.Fatalf("middleware: %+v", mw)
	}
	for name, host := range map[string]string{
		"dom-web-redir":    "(Host(`x.example.com`))",
		"dom-web-redir-wc": "(HostRegexp(`^[^.]+\\.example\\.dev$`))",
	} {
		r, ok := doc.HTTP.Routers[name]
		if !ok {
			t.Fatalf("missing router %s", name)
		}
		want := host + " && HeaderRegexp(`Cf-Visitor`, `\"scheme\":\\s*\"http\"`)"
		if r.Rule != want {
			t.Errorf("%s rule:\n got %s\nwant %s", name, r.Rule, want)
		}
		if r.Service != "noop@internal" || len(r.Middlewares) != 1 || r.Middlewares[0] != "dom-web-redir" {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// Each redirect beats the serving router of the same name, never reaches
	// the platform routes (rule length, at least 20), and keeps exact above wildcard.
	ex, wc := doc.HTTP.Routers["dom-web"], doc.HTTP.Routers["dom-web-wc"]
	rex, rwc := doc.HTTP.Routers["dom-web-redir"], doc.HTTP.Routers["dom-web-redir-wc"]
	if rex.Priority <= ex.Priority || rwc.Priority <= wc.Priority {
		t.Errorf("redirect must outrank its serving router: %d/%d %d/%d", rex.Priority, ex.Priority, rwc.Priority, wc.Priority)
	}
	if rwc.Priority >= ex.Priority || rex.Priority <= wc.Priority {
		t.Errorf("exact must stay above wildcard across apps: wc redirect %d, exact %d", rwc.Priority, ex.Priority)
	}
	if rex.Priority >= len("Host(`a.platform.test`)") {
		t.Errorf("redirect priority %d could outrank a platform route", rex.Priority)
	}
	// The serving routers do not depend on the header, so a request with no
	// Cf-Visitor (or with "https") is served as before.
	if strings.Contains(ex.Rule, "Cf-Visitor") || strings.Contains(wc.Rule, "Cf-Visitor") {
		t.Errorf("serving router must not depend on the header: %q %q", ex.Rule, wc.Rule)
	}
}

func TestDomainOnlyExactHasNoWildcardRedirect(t *testing.T) {
	w, _ := newDW(t)
	body, err := w.Render("web", []Host{{Name: "x.example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	var doc domDoc
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.HTTP.Routers["dom-web-redir-wc"]; ok || len(doc.HTTP.Routers) != 2 {
		t.Fatalf("routers: %+v", doc.HTTP.Routers)
	}
}

type redirectDoc struct {
	HTTP struct {
		Routers map[string]struct {
			Rule        string   `yaml:"rule"`
			Priority    int      `yaml:"priority"`
			Service     string   `yaml:"service"`
			Middlewares []string `yaml:"middlewares"`
		} `yaml:"routers"`
		Middlewares map[string]struct {
			RedirectRegex *struct {
				Regex       string `yaml:"regex"`
				Replacement string `yaml:"replacement"`
				Permanent   bool   `yaml:"permanent"`
			} `yaml:"redirectRegex"`
		} `yaml:"middlewares"`
	} `yaml:"http"`
}

func TestDefaultAddressRedirectPresent(t *testing.T) {
	w, _ := newDW(t)
	hosts := []Host{{Name: "www.example.com"}, {Name: "other.example.org"}}
	body, err := w.RenderRedirect("web", hosts, "www.example.com")
	if err != nil {
		t.Fatal(err)
	}
	var doc redirectDoc
	if err := yaml.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	r, ok := doc.HTTP.Routers["dom-web-primary"]
	if !ok {
		t.Fatalf("no default-address router:\n%s", body)
	}
	if r.Rule != "Host(`web-app.platform.test`)" || r.Service != "noop@internal" || r.Priority < 1000 {
		t.Fatalf("router: %+v", r)
	}
	if len(r.Middlewares) != 1 || r.Middlewares[0] != "dom-web-primary" {
		t.Fatalf("middlewares: %+v", r.Middlewares)
	}
	rr := doc.HTTP.Middlewares["dom-web-primary"].RedirectRegex
	if rr == nil || !rr.Permanent || rr.Replacement != "https://www.example.com${1}" {
		t.Fatalf("redirectRegex: %+v", rr)
	}
	// The path and query survive: apply the regex the way Traefik does.
	re := regexp.MustCompile(rr.Regex)
	got := re.ReplaceAllString("http://web.platform.test/a/b?x=1&y=2", rr.Replacement)
	if got != "https://www.example.com/a/b?x=1&y=2" {
		t.Fatalf("redirected to %q", got)
	}
	got = re.ReplaceAllString("http://web-app.platform.test/a?x=1", rr.Replacement)
	if got != "https://www.example.com/a?x=1" {
		t.Fatalf("new address redirected to %q", got)
	}
	if got := re.ReplaceAllString("https://web.platform.test/", rr.Replacement); got != "https://www.example.com/" {
		t.Fatalf("root redirected to %q", got)
	}
	// Other custom domains of the app still serve the app, no redirect between them.
	if s := doc.HTTP.Routers["dom-web"]; s.Service != "app-web@file" || s.Rule != "Host(`other.example.org`) || Host(`www.example.com`)" {
		t.Fatalf("serving router: %+v", s)
	}
}

func TestDefaultAddressRedirectAbsent(t *testing.T) {
	w, _ := newDW(t)
	body, err := w.RenderRedirect("web", []Host{{Name: "www.example.com"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "redirectRegex") || strings.Contains(string(body), "-primary") || strings.Contains(string(body), "web.platform.test") {
		t.Fatalf("unexpected redirect:\n%s", body)
	}
	plain, _ := w.Render("web", []Host{{Name: "www.example.com"}})
	if string(plain) != string(body) {
		t.Fatal("Render and RenderRedirect with no target must match")
	}
}

func TestDefaultAddressRedirectRefusesBadTargets(t *testing.T) {
	w, _ := newDW(t)
	hosts := []Host{{Name: "www.example.com"}, {Name: "example.dev", Wildcard: true}}
	for _, target := range []string{
		"unlisted.example.com",       // not one of the app's domains
		"example.dev",                // only present as a wildcard
		"platform.test",              // platform name
		"web.platform.test",          // the default address itself (a loop)
		"www.example.com/$1",         // would inject into the replacement
		"www.example.com${1}evil.io", // same
	} {
		if _, err := w.RenderRedirect("web", hosts, target); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: want ErrInvalid, got %v", target, err)
		}
	}
}

func TestDefaultAddressRedirectWrittenAndDropped(t *testing.T) {
	w, dir := newDW(t)
	ctx := context.Background()
	hosts := []Host{{Name: "www.example.com"}}
	if err := w.WriteDomainRoutes(ctx, "web", hosts, "www.example.com"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "dom-web.yml"))
	if !strings.Contains(string(b), "redirectRegex") {
		t.Fatalf("redirect not written:\n%s", b)
	}
	// The next sync with the primary gone drops it.
	if err := w.WriteDomainRoutes(ctx, "web", hosts, ""); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(filepath.Join(dir, "dom-web.yml"))
	if strings.Contains(string(b), "redirectRegex") {
		t.Fatalf("redirect not dropped:\n%s", b)
	}
	// No hosts at all removes the file, redirect or not.
	if err := w.WriteDomainRoutes(ctx, "web", nil, "www.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "dom-web.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file should be gone: %v", err)
	}
}

// With no suffix there is only one default address.
func TestPrimaryRedirectPlainTemplate(t *testing.T) {
	w, err := NewDomains(t.TempDir(), "platform.test", "{app}.{zone}")
	if err != nil {
		t.Fatal(err)
	}
	body, err := w.RenderRedirect("web", []Host{{Name: "www.example.com"}}, "www.example.com")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "rule: Host(`web.platform.test`)\n") || strings.Contains(string(body), "||  Host(`web") {
		t.Fatalf("plain template:\n%s", body)
	}
}
