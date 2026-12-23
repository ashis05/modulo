package routes

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayRouteWriteListDelete(t *testing.T) {
	dir := t.TempDir()
	w, err := NewGatewayWriter(dir, "platform.test")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const label, ctr = "dbg-0123456789", "modulo-dbgate-0123456789ab"
	if err := w.Write(ctx, label, ctr); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, label+".yml"))
	if !strings.Contains(string(b), "Host(`dbg-0123456789.platform.test`)") || !strings.Contains(string(b), "http://"+ctr+":8080") {
		t.Fatalf("route:\n%s", b)
	}
	// An app route and panel.yml in the same directory are not gateway routes, and vice versa.
	_ = os.WriteFile(filepath.Join(dir, "panel.yml"), []byte("x"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "app-demo.yml"), []byte("x"), 0o644)
	rs, err := w.List(ctx)
	if err != nil || len(rs) != 1 || rs[0].Label != label || rs[0].Container != ctr {
		t.Fatalf("list: %+v %v", rs, err)
	}
	app, _ := New(dir, "platform.test", "{app}-app.{zone}")
	if apps, _ := app.List(ctx); len(apps) != 1 || apps[0].AppSlug != "demo" {
		t.Fatalf("the app writer saw a gateway route: %+v", apps)
	}
	for _, bad := range []string{"dbg-xyz", "app-demo", "dbg-0123456789/../x", "demo"} {
		if w.Write(ctx, bad, ctr) == nil {
			t.Errorf("label %q accepted", bad)
		}
	}
	if w.Write(ctx, label, "modulo-demo-abc123") == nil {
		t.Error("an app container was accepted")
	}
	if err := w.Delete(ctx, label); err != nil {
		t.Fatal(err)
	}
	if err := w.Delete(ctx, label); err != nil { // already gone
		t.Fatal(err)
	}
	if rs, _ := w.List(ctx); len(rs) != 0 {
		t.Fatalf("left: %+v", rs)
	}
	if _, err := NewGatewayWriter(dir, "bad/suffix"); err == nil {
		t.Error("a bad suffix was accepted")
	}
}
