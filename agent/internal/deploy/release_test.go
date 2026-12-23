package deploy

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestReleaseBudgetAndSkip(t *testing.T) {
	d := testDeployment()
	if skip, _ := releaseSkipFor(d); !skip || releaseBudget(d) != 0 {
		t.Fatal("no command: nothing to run")
	}
	d.ReleaseCommand = pgtype.Text{String: "migrate", Valid: true}
	d.ReleaseTimeoutSeconds = 900
	d.Trigger = "push"
	if skip, _ := releaseSkipFor(d); skip || releaseBudget(d) != 900*time.Second {
		t.Fatalf("budget = %v", releaseBudget(d))
	}
	d.ReleaseTimeoutSeconds = 5 // out of range (the CHECK prevents it): the default
	if releaseTimeout(d) != 600*time.Second {
		t.Fatalf("timeout = %v", releaseTimeout(d))
	}
	d.Trigger = "rollback"
	if skip, rb := releaseSkipFor(d); !skip || !rb || releaseBudget(d) != 0 {
		t.Fatal("a rollback deploy skips the release command")
	}
}
