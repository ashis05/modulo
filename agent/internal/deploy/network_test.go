package deploy

import (
	"context"
	"errors"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/google/uuid"
)

func TestEnsureProjectNetworkConnectsTraefikEveryTime(t *testing.T) {
	f := &dockerx.Fake{}
	p := uuid.New()
	name, created, err := EnsureProjectNetwork(context.Background(), f, "modulo-traefik-1", p, 7)
	if err != nil || !created || name != "proj_"+p.String() {
		t.Fatalf("first call = %q, %v, %v", name, created, err)
	}
	_, created, err = EnsureProjectNetwork(context.Background(), f, "modulo-traefik-1", p, 7)
	if err != nil || created {
		t.Fatalf("second call created=%v err=%v, want idempotent", created, err)
	}
	if got := len(f.CallsTo("ConnectNetwork")); got != 2 {
		t.Fatalf("ConnectNetwork calls = %d, want 2 (idempotent repair)", got)
	}
	if f.Networks[name].SubnetIndex != 7 || f.Networks[name].Labels["modulo.project"] != p.String() {
		t.Fatalf("network spec = %+v", f.Networks[name])
	}
}

func TestEnsureProjectNetworkReportsFailures(t *testing.T) {
	f := &dockerx.Fake{}
	f.Fail = map[string]error{"EnsureNetwork": errors.New("daemon down")}
	if _, _, err := EnsureProjectNetwork(context.Background(), f, "t", uuid.New(), 1); err == nil {
		t.Fatal("want error")
	}
	f2 := &dockerx.Fake{}
	if _, _, err := EnsureProjectNetwork(context.Background(), f2, "t", uuid.New(), 300); err == nil {
		t.Fatal("subnet index out of range must fail")
	}
}
