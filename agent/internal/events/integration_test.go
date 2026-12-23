//go:build integration

package events_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/events"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const sha1 = "1111111111111111111111111111111111111111"
const sha2 = "2222222222222222222222222222222222222222"

func newDeps(pool *pgxpool.Pool) deps.Deps {
	return deps.Deps{Pool: pool, Q: db.New(pool), Config: config.Config{}, Log: slog.New(slog.DiscardHandler)}
}

func deliver(t *testing.T, pool *pgxpool.Pool, event string, payload any) uuid.UUID {
	t.Helper()
	id := uuid.New()
	b, _ := json.Marshal(payload)
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO github_deliveries (delivery_id, event, payload) VALUES ($1, $2, $3)`, id, event, b); err != nil {
		t.Fatal(err)
	}
	return id
}

func process(t *testing.T, pool *pgxpool.Pool, event string, payload any) uuid.UUID {
	t.Helper()
	id := deliver(t, pool, event, payload)
	if err := events.Process(context.Background(), newDeps(pool), id); err != nil {
		t.Fatalf("process %s: %v", event, err)
	}
	var processed bool
	if err := pool.QueryRow(context.Background(), `SELECT processed_at IS NOT NULL FROM github_deliveries WHERE delivery_id = $1`, id).Scan(&processed); err != nil || !processed {
		t.Fatalf("delivery not marked processed (%v)", err)
	}
	return id
}

// installationCreated has the shape GitHub sends for "All repositories":
// repository entries have id, node_id, name, full_name and private only.
func installationCreated(action string) map[string]any {
	return map[string]any{
		"action": action,
		"installation": map[string]any{
			"id": 777, "account": map[string]any{"login": "alice", "type": "User"},
		},
		"repositories": []map[string]any{
			{"id": 101, "name": "modulo", "full_name": "alice/modulo", "private": false},
			{"id": 102, "name": "web-api", "full_name": "alice/web-api", "private": true},
			{"id": 103, "name": "web-next", "full_name": "alice/web-next", "private": true},
		},
	}
}

func TestInstallationCreatedStoresInstallationAndAllRepos(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	process(t, pool, "installation", installationCreated("created"))

	var login, typ string
	if err := pool.QueryRow(ctx, `SELECT account_login, account_type FROM github_installations WHERE installation_id = 777`).Scan(&login, &typ); err != nil {
		t.Fatal(err)
	}
	if login != "alice" || typ != "User" {
		t.Fatalf("installation = %s/%s", login, typ)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM github_repos WHERE installation_id = 777 AND default_branch = 'main'`); n != 3 {
		t.Fatalf("repos = %d, want 3", n)
	}
	var private bool
	_ = pool.QueryRow(ctx, `SELECT private FROM github_repos WHERE repo_id = 102`).Scan(&private)
	if !private {
		t.Fatal("private flag lost")
	}

	// A later fetch learns the real default branch; a webhook replay must not erase it.
	if _, err := pool.Exec(ctx, `UPDATE github_repos SET default_branch = 'develop' WHERE repo_id = 101`); err != nil {
		t.Fatal(err)
	}
	process(t, pool, "installation", installationCreated("created"))
	var br string
	_ = pool.QueryRow(ctx, `SELECT default_branch FROM github_repos WHERE repo_id = 101`).Scan(&br)
	if br != "develop" {
		t.Fatalf("default_branch overwritten: %s", br)
	}
}

func TestProcessedDeliveryIsSkipped(t *testing.T) {
	pool, _ := testdb.New(t)
	id := process(t, pool, "installation", installationCreated("created"))
	if _, err := pool.Exec(context.Background(), `DELETE FROM github_repos`); err != nil {
		t.Fatal(err)
	}
	if err := events.Process(context.Background(), newDeps(pool), id); err != nil {
		t.Fatal(err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM github_repos`); n != 0 {
		t.Fatalf("a processed delivery was applied again (%d repos)", n)
	}
}

func TestInstallationLifecycle(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	process(t, pool, "installation", installationCreated("created"))

	suspended := func() bool {
		var s bool
		if err := pool.QueryRow(ctx, `SELECT suspended_at IS NOT NULL FROM github_installations WHERE installation_id = 777`).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	process(t, pool, "installation", installationCreated("suspend"))
	if !suspended() {
		t.Fatal("suspend did not set suspended_at")
	}
	process(t, pool, "installation", installationCreated("unsuspend"))
	if suspended() {
		t.Fatal("unsuspend did not clear suspended_at")
	}
	process(t, pool, "installation", installationCreated("new_permissions_accepted"))

	// Deleted with an app still on a repo: rows stay, installation suspended.
	proj := testdb.Project(t, pool, "p1")
	testdb.App(t, pool, proj, "site", 101, "main")
	process(t, pool, "installation", installationCreated("deleted"))
	if !suspended() || testdb.Count(t, pool, `SELECT 1 FROM github_repos`) != 3 {
		t.Fatal("deleted installation with an app must be kept and suspended")
	}
	// Deleted with no apps: gone, repos cascade.
	if _, err := pool.Exec(ctx, `DELETE FROM apps`); err != nil {
		t.Fatal(err)
	}
	process(t, pool, "installation", installationCreated("deleted"))
	if testdb.Count(t, pool, `SELECT 1 FROM github_installations`) != 0 || testdb.Count(t, pool, `SELECT 1 FROM github_repos`) != 0 {
		t.Fatal("installation and repos should be deleted")
	}
}

func TestInstallationRepositoriesAddedAndRemoved(t *testing.T) {
	pool, _ := testdb.New(t)
	process(t, pool, "installation", installationCreated("created"))
	proj := testdb.Project(t, pool, "p1")
	testdb.App(t, pool, proj, "site", 101, "main")

	process(t, pool, "installation_repositories", map[string]any{
		"action":       "added",
		"installation": map[string]any{"id": 777, "account": map[string]any{"login": "alice", "type": "User"}},
		"repositories_added": []map[string]any{
			{"id": 104, "name": "new", "full_name": "alice/new", "private": true},
		},
	})
	if n := testdb.Count(t, pool, `SELECT 1 FROM github_repos WHERE repo_id = 104`); n != 1 {
		t.Fatal("added repo missing")
	}
	process(t, pool, "installation_repositories", map[string]any{
		"action":       "removed",
		"installation": map[string]any{"id": 777, "account": map[string]any{"login": "alice", "type": "User"}},
		"repositories_removed": []map[string]any{
			{"id": 101, "full_name": "alice/modulo"}, // an app uses it: kept
			{"id": 102, "full_name": "alice/web-api"},
		},
	})
	if testdb.Count(t, pool, `SELECT 1 FROM github_repos WHERE repo_id = 101`) != 1 {
		t.Fatal("repo used by an app must be kept")
	}
	if testdb.Count(t, pool, `SELECT 1 FROM github_repos WHERE repo_id = 102`) != 0 {
		t.Fatal("unused removed repo must be deleted")
	}
}

func push(ref, after string, deleted bool) map[string]any {
	return map[string]any{
		"ref": ref, "after": after, "deleted": deleted,
		"repository":  map[string]any{"id": 101},
		"head_commit": map[string]any{"message": "fix: the thing\n\nlong body"},
	}
}

func TestPush(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	process(t, pool, "installation", installationCreated("created"))
	proj := testdb.Project(t, pool, "p1")
	// A monorepo: two apps on the same repo and branch, one on another branch.
	a1 := testdb.App(t, pool, proj, "web", 101, "main")
	testdb.App(t, pool, proj, "backend", 101, "main")
	testdb.App(t, pool, proj, "staging", 101, "staging")
	// A push builds directly only when the pusher is a project admin.
	admin := newPerson(t, pool, 5001, true)
	testdb.Member(t, pool, proj, admin.id, "admin")
	push := func(ref, after string, deleted bool) map[string]any { return admin.pushes(push(ref, after, deleted)) }

	builds := func() int { return testdb.Count(t, pool, `SELECT 1 FROM builds`) }
	jobs := func() int { return testdb.Count(t, pool, `SELECT 1 FROM jobs WHERE type = 'build'`) }

	// Ignored pushes.
	process(t, pool, "push", push("refs/heads/other", sha1, false))
	process(t, pool, "push", push("refs/tags/v1", sha1, false))
	process(t, pool, "push", push("refs/heads/main", "0000000000000000000000000000000000000000", true))
	if builds() != 0 || jobs() != 0 {
		t.Fatalf("ignored pushes created %d builds, %d jobs", builds(), jobs())
	}

	process(t, pool, "push", push("refs/heads/main", sha1, false))
	if builds() != 2 || jobs() != 2 {
		t.Fatalf("builds=%d jobs=%d, want 2 and 2", builds(), jobs())
	}
	var msg, trig string
	var reqBy *uuid.UUID
	if err := pool.QueryRow(ctx, `SELECT commit_message, trigger, requested_by FROM builds WHERE app_id = $1`, a1).Scan(&msg, &trig, &reqBy); err != nil {
		t.Fatal(err)
	}
	if msg != "fix: the thing" || trig != "push" || reqBy != nil {
		t.Fatalf("build row: %q %q %v", msg, trig, reqBy)
	}
	// Each job points at its build and has the project, no requester.
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM jobs j JOIN builds b ON b.id::text = j.payload->>'build_id'
		WHERE j.type = 'build' AND j.project_id = $1 AND j.requested_by IS NULL AND j.status = 'queued'`, proj).Scan(&n)
	if n != 2 {
		t.Fatalf("well-formed build jobs = %d", n)
	}

	// Redelivery (a different delivery id, same commit): no second build.
	process(t, pool, "push", push("refs/heads/main", sha1, false))
	if builds() != 2 || jobs() != 2 {
		t.Fatalf("redelivery duplicated builds: %d/%d", builds(), jobs())
	}
	// A new commit builds again.
	process(t, pool, "push", push("refs/heads/main", sha2, false))
	if builds() != 4 {
		t.Fatalf("builds = %d, want 4", builds())
	}

	// Suspended installation: skipped.
	if _, err := pool.Exec(ctx, `UPDATE github_installations SET suspended_at = now()`); err != nil {
		t.Fatal(err)
	}
	process(t, pool, "push", push("refs/heads/main", fmt.Sprintf("%040d", 3), false))
	if builds() != 4 {
		t.Fatalf("suspended installation built: %d", builds())
	}
}

func TestPingAndUnknownEventsAreMarkedProcessed(t *testing.T) {
	pool, _ := testdb.New(t)
	process(t, pool, "ping", map[string]any{"zen": "x"})
	process(t, pool, "star", map[string]any{})
}
