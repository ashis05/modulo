package routes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const golden = `# Written by the Modulo agent from the database. Do not edit.
http:
    routers:
        app-hello:
            entryPoints:
                - web
            rule: Host(` + "`hello-app.platform.test`" + `)
            service: app-hello
    services:
        app-hello:
            loadBalancer:
                servers:
                    - url: http://modulo-hello-0a1b2c3d:8080
`

func newWriter(t *testing.T) (*Writer, string) {
	t.Helper()
	dir := t.TempDir()
	w, err := New(dir, "platform.test", "{app}-app.{zone}")
	if err != nil {
		t.Fatal(err)
	}
	return w, dir
}

func TestWriteMatchesGoldenFile(t *testing.T) {
	w, dir := newWriter(t)
	if err := w.Write(context.Background(), "hello", "modulo-hello-0a1b2c3d", 8080); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "app-hello.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != golden {
		t.Fatalf("file =\n%s\nwant\n%s", got, golden)
	}
	st, _ := os.Stat(filepath.Join(dir, "app-hello.yml"))
	if st.Mode().Perm() != 0o644 {
		t.Fatalf("mode = %v, want 0644", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "app-hello.yml.tmp")); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
}

func TestHostileInputIsRefused(t *testing.T) {
	w, dir := newWriter(t)
	ctx := context.Background()
	for _, slug := range []string{"../x", "a--b", "Upper", "", "a/b", "-a", "a-", "modulo", "www", "s3", "dbg-0123456789", "a.b", "x\nhttp:", strings.Repeat("a", 41)} {
		if err := w.Write(ctx, slug, "modulo-x-0a", 8080); !errors.Is(err, ErrInvalid) {
			t.Errorf("slug %q: err = %v, want ErrInvalid", slug, err)
		}
		if err := w.Remove(ctx, slug); !errors.Is(err, ErrInvalid) {
			t.Errorf("remove slug %q: err = %v, want ErrInvalid", slug, err)
		}
	}
	for _, c := range []string{"", "modulo-", "evil", "modulo-x-ZZ", "modulo-x/../y-0a", "modulo-x-0a:80/ ", "modulo-x-0a\n"} {
		if err := w.Write(ctx, "hello", c, 8080); !errors.Is(err, ErrInvalid) {
			t.Errorf("container %q: err = %v, want ErrInvalid", c, err)
		}
	}
	for _, p := range []int{0, -1, 65536} {
		if err := w.Write(ctx, "hello", "modulo-hello-0a", p); !errors.Is(err, ErrInvalid) {
			t.Errorf("port %d: err = %v, want ErrInvalid", p, err)
		}
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("refused writes left files: %v", es)
	}
}

func TestBadDomainRefused(t *testing.T) {
	for _, d := range []string{"", "a b", "x`)||Host(`y", "..", "a..b"} {
		if _, err := New(t.TempDir(), d, "{app}-app.{zone}"); err == nil {
			t.Errorf("domain %q accepted", d)
		}
	}
}

func TestCrashBetweenWriteAndRenameKeepsOldFile(t *testing.T) {
	w, dir := newWriter(t)
	ctx := context.Background()
	if err := w.Write(ctx, "hello", "modulo-hello-0a1b2c3d", 8080); err != nil {
		t.Fatal(err)
	}
	w.beforeRename = func() error { return errors.New("crash") }
	if err := w.Write(ctx, "hello", "modulo-hello-ffffffff", 9090); err == nil {
		t.Fatal("expected the simulated crash")
	}
	got, _ := os.ReadFile(filepath.Join(dir, "app-hello.yml"))
	if string(got) != golden {
		t.Fatalf("old file changed:\n%s", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "app-hello.yml.tmp")); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
}

func TestListRemoveAndForeignFiles(t *testing.T) {
	w, dir := newWriter(t)
	ctx := context.Background()
	panel := filepath.Join(dir, "panel.yml")
	if err := os.WriteFile(panel, []byte("panel"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = w.Write(ctx, "b-app", "modulo-b-app-01", 3000)
	_ = w.Write(ctx, "a-app", "modulo-a-app-02", 8080)
	_ = os.WriteFile(filepath.Join(dir, "app-c.yml.tmp"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "app-BAD.yml"), []byte("x"), 0o644)

	got, err := w.List(ctx)
	if err != nil || len(got) != 2 || got[0].AppSlug != "a-app" || got[1].AppSlug != "b-app" {
		t.Fatalf("List = %+v, %v", got, err)
	}
	if got[0].ContainerName != "modulo-a-app-02" || got[0].Port != 8080 || got[1].Port != 3000 {
		t.Fatalf("List did not read targets back: %+v", got)
	}
	if err := w.Remove(ctx, "a-app"); err != nil {
		t.Fatal(err)
	}
	if err := w.Remove(ctx, "a-app"); err != nil {
		t.Fatalf("removing a missing route must succeed: %v", err)
	}
	if b, _ := os.ReadFile(panel); string(b) != "panel" {
		t.Fatal("panel.yml was touched")
	}
}

func TestPlainTemplateAddress(t *testing.T) {
	dir := t.TempDir()
	w, err := New(dir, "platform.test", "{app}.{zone}")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Write(context.Background(), "hello", "modulo-hello-0a1b2c3d", 8080); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "app-hello.yml"))
	if want := strings.Replace(golden, "hello-app.platform.test", "hello.platform.test", 1); string(got) != want {
		t.Fatalf("file =\n%s", got)
	}
}

func TestBadTemplateRefused(t *testing.T) {
	for _, tpl := range []string{"", "{app}.apps.{zone}", "{app}-app.example.com"} {
		if _, err := New(t.TempDir(), "platform.test", tpl); !errors.Is(err, ErrInvalid) {
			t.Errorf("template %q: err = %v", tpl, err)
		}
	}
}
