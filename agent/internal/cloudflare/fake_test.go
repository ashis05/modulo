package cloudflare

import (
	"context"
	"errors"
	"testing"
)

func TestFakeHostnameLifecycle(t *testing.T) {
	f := &Fake{}
	ctx := context.Background()
	h, err := f.CreateCustomHostname(ctx, "z", CreateHostnameInput{Hostname: "www.example.com"})
	if err != nil || h.Status != HostnamePending || len(h.Records) == 0 {
		t.Fatalf("create: %+v %v", h, err)
	}
	if _, err := f.CreateCustomHostname(ctx, "z", CreateHostnameInput{Hostname: "www.example.com"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("duplicate: %v", err)
	}
	f.SetStatus(h.ID, HostnameActive, SSLActive)
	got, _ := f.GetCustomHostname(ctx, "z", h.ID)
	if got.Status != HostnameActive {
		t.Fatalf("status %q", got.Status)
	}
	if n, _ := f.CountCustomHostnames(ctx, "z"); n != 1 {
		t.Fatalf("count %d", n)
	}
	f.FailOnce = map[string]error{"GetCustomHostname": ErrRateLimited}
	if _, err := f.GetCustomHostname(ctx, "z", h.ID); !errors.Is(err, ErrRateLimited) {
		t.Fatalf("injected: %v", err)
	}
	if err := f.DeleteCustomHostname(ctx, "z", h.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.GetCustomHostname(ctx, "z", h.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestFakeFindZoneLongestSuffix(t *testing.T) {
	f := &Fake{ZoneList: []Zone{{ID: "1", Name: "example.com"}, {ID: "2", Name: "sub.example.com"}}}
	z, err := f.FindZone(context.Background(), "*.sub.example.com")
	if err != nil || z.ID != "2" {
		t.Fatalf("%+v %v", z, err)
	}
	if _, err := f.FindZone(context.Background(), "other.dev"); !errors.Is(err, ErrZoneNotFound) {
		t.Fatalf("%v", err)
	}
}
