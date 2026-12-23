package routes

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const s3Golden = `# Written by the Modulo agent from the database. Do not edit.
http:
    middlewares:
        modulo-s3-headers:
            headers:
                contentTypeNosniff: true
                customResponseHeaders:
                    Cache-Control: private, no-store
                    Content-Security-Policy: sandbox; default-src 'none'
                frameDeny: true
                referrerPolicy: no-referrer
    routers:
        modulo-s3:
            entryPoints:
                - web
            middlewares:
                - modulo-s3-headers
            observability:
                accessLogs: false
            rule: Host(` + "`s3.platform.test`" + `) && ClientIP(` + "`172.28.0.0/16`" + `)
            service: modulo-s3
    services:
        modulo-s3:
            loadBalancer:
                passHostHeader: true
                servers:
                    - url: http://garage:3900
`

func TestS3RouteMatchesGoldenAndMode(t *testing.T) {
	dir := t.TempDir()
	w, _ := NewS3Writer(dir)
	if err := w.Write(context.Background(), "Platform.Test"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "s3.yml"))
	if string(got) != s3Golden {
		t.Fatalf("file =\n%s\nwant\n%s", got, s3Golden)
	}
	if st, _ := os.Stat(filepath.Join(dir, "s3.yml")); st.Mode().Perm() != 0o644 {
		t.Fatalf("mode %v", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(dir, "s3.yml.tmp")); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
}

// The router names one host, and only one: nothing here can match an app's hostname.
func TestS3RouteMatchesOnlyTheS3Host(t *testing.T) {
	w, _ := NewS3Writer(t.TempDir())
	b, err := w.Render("platform.test")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Count(s, "Host(") != 1 || !strings.Contains(s, "ClientIP(`172.28.0.0/16`)") ||
		strings.Contains(s, "HostRegexp") || strings.Contains(s, "PathPrefix") || strings.Contains(s, "|| ") {
		t.Fatalf("the rule must be one Host plus the ClientIP rule:\n%s", s)
	}
	if strings.Contains(s, ":3903") || strings.Contains(s, "labels") {
		t.Fatal("only the S3 port may be routed")
	}
}

func TestS3RouteHostileDomainRefused(t *testing.T) {
	dir := t.TempDir()
	w, _ := NewS3Writer(dir)
	for _, d := range []string{"", "a b.test", "x`) || Host(`y", "../x", "a..b", "a.test/ ", "*.test"} {
		if err := w.Write(context.Background(), d); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", d, err)
		}
	}
	if w.Exists() {
		t.Fatal("a refused write must leave no file")
	}
}

func TestS3RouteRewriteRemoveAndCrash(t *testing.T) {
	dir := t.TempDir()
	w, _ := NewS3Writer(dir)
	ctx := context.Background()
	if err := w.Write(ctx, "one.test"); err != nil {
		t.Fatal(err)
	}
	st1, _ := os.Stat(w.path())
	if err := w.Write(ctx, "one.test"); err != nil { // identical: untouched
		t.Fatal(err)
	}
	if st2, _ := os.Stat(w.path()); !st2.ModTime().Equal(st1.ModTime()) {
		t.Fatal("an identical file was rewritten")
	}
	w.beforeRename = func() error { return errors.New("crash") }
	if err := w.Write(ctx, "two.test"); err == nil {
		t.Fatal("want the crash")
	}
	if b, _ := os.ReadFile(w.path()); !strings.Contains(string(b), "s3.one.test") {
		t.Fatal("a crash before the rename must leave the old file")
	}
	if _, err := os.Stat(w.path() + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}
	w.beforeRename = nil
	if err := w.Remove(ctx); err != nil || w.Exists() {
		t.Fatalf("remove: %v exists=%v", err, w.Exists())
	}
	if err := w.Remove(ctx); err != nil { // already gone
		t.Fatal(err)
	}
}

// s3.yml is not an app route: the app writer neither lists nor removes it.
func TestS3FileIsInvisibleToTheAppWriter(t *testing.T) {
	w, dir := newWriter(t)
	s3, _ := NewS3Writer(dir)
	if err := s3.Write(context.Background(), "platform.test"); err != nil {
		t.Fatal(err)
	}
	if err := w.Write(context.Background(), "hello", "modulo-hello-0a1b2c3d", 8080); err != nil {
		t.Fatal(err)
	}
	list, err := w.List(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("list = %v %v", list, err)
	}
	if !s3.Exists() {
		t.Fatal("s3.yml vanished")
	}
}
