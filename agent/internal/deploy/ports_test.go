package deploy

import (
	"context"
	"testing"
)

func TestFakeRouter(t *testing.T) {
	ctx := context.Background()
	r := &FakeRouter{}
	_ = r.Write(ctx, "b", "c2", 8080)
	_ = r.Write(ctx, "a", "c1", 3000)
	_ = r.Write(ctx, "a", "c3", 3000)
	got, _ := r.List(ctx)
	if len(got) != 2 || got[0].AppSlug != "a" || got[0].ContainerName != "c3" {
		t.Fatalf("%+v", got)
	}
	_ = r.Remove(ctx, "a")
	if got, _ = r.List(ctx); len(got) != 1 {
		t.Fatalf("%+v", got)
	}
}
