package handlers

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ashis05/modulo/agent/internal/cloudflare"
	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/deps"
)

// A token installed after the agent started is used by the next job, and a
// deleted token file switches Cloudflare off again, with no restart.
func TestPlatformTokenIsReadAtJobTime(t *testing.T) {
	file := filepath.Join(t.TempDir(), "cf-api-token")
	old := PlatformCloudflare
	t.Cleanup(func() { PlatformCloudflare = old })
	var got string
	PlatformCloudflare = func(tok config.Secret) cloudflare.API { got = tok.Value(); return &cloudflare.Fake{} }

	svc := newDomainService(deps.Deps{Config: config.Config{
		AppDomain: "platform.test", CFAPITokenFile: file, CFZoneID: "0123456789abcdef0123456789abcdef",
	}})
	if _, err := svc.API(); !errors.Is(err, config.ErrCloudflareNotConfigured) {
		t.Fatalf("no token file yet: err = %v, want not configured", err)
	}
	if err := os.WriteFile(file, []byte("first-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.API(); err != nil || got != "first-token" {
		t.Fatalf("after install: err = %v, token = %q", err, got)
	}
	if err := os.WriteFile(file, []byte("rotated-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.API(); err != nil || got != "rotated-token" {
		t.Fatalf("after rotation: err = %v, token = %q", err, got)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.API(); !errors.Is(err, config.ErrCloudflareNotConfigured) {
		t.Fatalf("after delete: err = %v, want not configured", err)
	}
}
