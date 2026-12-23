package dbaccess

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
)

// With DBGATE_IMAGE or ACCESS_* empty the reconcile hook and the reaper do
// nothing at all: no Docker call, no database query (Q is nil and would panic).
func TestOffMeansNothingHappens(t *testing.T) {
	dk := &dockerx.Fake{}
	d := deps.Deps{Docker: dk} // no Config: desktop access is not configured
	if err := Reconcile(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	StartReaper(ctx, d) // returns at once
	if len(dk.Calls) != 0 {
		t.Fatalf("docker calls with desktop access off: %v", dk.Calls)
	}
	// Deleting a database with desktop access off and no desktop rows is a no-op
	// for a missing database id too.
	if err := RevokeAllForDatabase(context.Background(), d, "not-a-uuid"); err == nil {
		t.Fatal("a bad id was accepted")
	}
}
