//go:build integration

package events_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/events"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// person is a Modulo user who signed in with GitHub (accounts row) and can be
// the sender of a push.
type person struct {
	id       uuid.UUID
	login    string
	githubID int64
}

func newPerson(t *testing.T, pool *pgxpool.Pool, githubID int64, platformAdmin bool) person {
	t.Helper()
	id := testdb.User(t, pool, platformAdmin)
	var login string
	if err := pool.QueryRow(context.Background(), `SELECT login FROM users WHERE id = $1`, id).Scan(&login); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO accounts (user_id, provider_id, account_id) VALUES ($1, 'github', $2)`, id, fmt.Sprint(githubID)); err != nil {
		t.Fatal(err)
	}
	return person{id: id, login: login, githubID: githubID}
}

// pushes adds this person as the push's sender and pusher.
func (p person) pushes(payload map[string]any) map[string]any {
	payload["sender"] = map[string]any{"id": p.githubID, "login": p.login, "type": "User"}
	payload["pusher"] = map[string]any{"name": p.login}
	return payload
}

func withSender(payload map[string]any, id int64, login, typ, pusherName string) map[string]any {
	payload["sender"] = map[string]any{"id": id, "login": login, "type": typ}
	payload["pusher"] = map[string]any{"name": pusherName}
	return payload
}

func sha(n int) string { return fmt.Sprintf("%040x", n) }

type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	p1   uuid.UUID
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	process(t, pool, "installation", installationCreated("created"))
	p1 := testdb.Project(t, pool, "p1")
	testdb.App(t, pool, p1, "web", 101, "main")
	return &env{t: t, pool: pool, p1: p1}
}

func (e *env) count(q string, args ...any) int { return testdb.Count(e.t, e.pool, q, args...) }
func (e *env) builds() int                     { return e.count(`SELECT 1 FROM builds`) }
func (e *env) status(commit string) string {
	var s string
	if err := e.pool.QueryRow(context.Background(), `SELECT status FROM change_requests WHERE commit_sha = $1`, commit).Scan(&s); err != nil {
		return "none"
	}
	return s
}

func TestPusherWhoIsNotAnAdminWaitsForApproval(t *testing.T) {
	e := newEnv(t)
	admin := newPerson(t, e.pool, 5001, false)
	testdb.Member(t, e.pool, e.p1, admin.id, "admin")
	blocked := newPerson(t, e.pool, 5003, false)
	testdb.Member(t, e.pool, e.p1, blocked.id, "admin")
	testdb.Block(t, e.pool, blocked.id)
	dev := newPerson(t, e.pool, 5004, false)
	testdb.Member(t, e.pool, e.p1, dev.id, "developer")
	outsider := newPerson(t, e.pool, 5005, false) // a user, but not in this project

	cases := []struct {
		name    string
		payload map[string]any
	}{
		{"unknown sender", withSender(push("refs/heads/main", sha(1), false), 9999, "stranger", "User", "stranger")},
		{"no sender at all", push("refs/heads/main", sha(1), false)},
		{"a bot with an admin's id", withSender(push("refs/heads/main", sha(1), false), admin.githubID, admin.login, "Bot", admin.login)},
		{"a [bot] login", withSender(push("refs/heads/main", sha(1), false), admin.githubID, "x[bot]", "User", "x[bot]")},
		{"ghost", withSender(push("refs/heads/main", sha(1), false), admin.githubID, "ghost", "User", "ghost")},
		{"pusher differs from sender", withSender(push("refs/heads/main", sha(1), false), admin.githubID, admin.login, "User", "someone-else")},
		{"blocked admin", blocked.pushes(push("refs/heads/main", sha(1), false))},
		{"developer", dev.pushes(push("refs/heads/main", sha(1), false))},
		{"user outside the project", outsider.pushes(push("refs/heads/main", sha(1), false))},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			commit := sha(100 + i)
			c.payload["after"] = commit
			process(t, e.pool, "push", c.payload)
			if e.builds() != 0 {
				t.Fatalf("a member's push built %d times", e.builds())
			}
			if got := e.status(commit); got != "pending" {
				t.Fatalf("request status = %q, want pending", got)
			}
			if n := e.count(`SELECT 1 FROM change_requests WHERE status = 'pending' AND project_id = $1`, e.p1); n != 1 {
				t.Fatalf("pending requests = %d", n)
			}
			// The request holds app_deploy items and a 64 hex hash, and no user for the unknown.
			var plan string
			var hash string
			if err := e.pool.QueryRow(context.Background(), `SELECT plan->0->>'type' || ':' || (plan->0->>'app') || ':' || jsonb_array_length(plan), plan_hash FROM change_requests WHERE commit_sha = $1`, commit).Scan(&plan, &hash); err != nil {
				t.Fatal(err)
			}
			if len(hash) != 64 || plan != "app_deploy:web:1" {
				t.Fatalf("plan %s hash %q", plan, hash)
			}
		})
	}

	// The same admin, pushing as themselves, builds directly.
	process(t, e.pool, "push", admin.pushes(push("refs/heads/main", sha(7), false)))
	if e.builds() != 1 {
		t.Fatalf("admin push builds = %d", e.builds())
	}
	if n := e.count(`SELECT 1 FROM change_requests WHERE status = 'pending'`); n != 0 {
		t.Fatalf("an admin's newer push must supersede the pending request, %d pending", n)
	}
}

func TestPusherWithoutApprovalRightsIsRecorded(t *testing.T) {
	e := newEnv(t)
	process(t, e.pool, "push", withSender(push("refs/heads/main", sha(1), false), 9999, "stranger", "User", "stranger"))
	var by *uuid.UUID
	var ghID *int64
	var login *string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT requested_by, pusher_github_id, pusher_login FROM change_requests`).Scan(&by, &ghID, &login); err != nil {
		t.Fatal(err)
	}
	if by != nil || ghID == nil || *ghID != 9999 || login == nil || *login != "stranger" {
		t.Fatalf("recorded %v %v %v", by, ghID, login)
	}
	if n := e.count(`SELECT 1 FROM audit_log WHERE action = 'change.requested'`); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
}

func TestAdminOfOneProjectIsAMemberInAnother(t *testing.T) {
	e := newEnv(t)
	p2 := testdb.Project(t, e.pool, "p2")
	testdb.App(t, e.pool, p2, "other", 101, "main")
	a := newPerson(t, e.pool, 5001, false)
	testdb.Member(t, e.pool, e.p1, a.id, "admin")
	testdb.Member(t, e.pool, p2, a.id, "developer")

	process(t, e.pool, "push", a.pushes(push("refs/heads/main", sha(1), false)))
	if n := e.count(`SELECT 1 FROM builds b JOIN apps x ON x.id = b.app_id WHERE x.project_id = $1`, e.p1); n != 1 {
		t.Fatalf("project A builds = %d", n)
	}
	if n := e.count(`SELECT 1 FROM builds b JOIN apps x ON x.id = b.app_id WHERE x.project_id = $1`, p2); n != 0 {
		t.Fatalf("project B built for a developer: %d", n)
	}
	if n := e.count(`SELECT 1 FROM change_requests WHERE project_id = $1 AND status = 'pending'`, p2); n != 1 {
		t.Fatalf("project B pending = %d", n)
	}
	if n := e.count(`SELECT 1 FROM change_requests WHERE project_id = $1`, e.p1); n != 0 {
		t.Fatalf("project A got a request: %d", n)
	}
}

func TestPlatformAdminWithoutMembershipBuilds(t *testing.T) {
	e := newEnv(t)
	root := newPerson(t, e.pool, 5001, true)
	process(t, e.pool, "push", root.pushes(push("refs/heads/main", sha(1), false)))
	if e.builds() != 1 {
		t.Fatalf("builds = %d", e.builds())
	}
}

func TestTheSameDeliveryIsNeverRecordedTwice(t *testing.T) {
	e := newEnv(t)
	id := process(t, e.pool, "push", push("refs/heads/main", sha(1), false))
	if err := events.Process(context.Background(), newDeps(e.pool), id); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT 1 FROM change_requests`); n != 1 {
		t.Fatalf("requests = %d", n)
	}
	if n := e.count(`SELECT 1 FROM audit_log WHERE action = 'change.requested'`); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
}

// A new event at an old commit (a force push back) is decided afresh.
func TestForcePushBackToAnOlderCommitIsDecidedAfresh(t *testing.T) {
	e := newEnv(t)
	admin := newPerson(t, e.pool, 5001, false)
	testdb.Member(t, e.pool, e.p1, admin.id, "admin")
	process(t, e.pool, "push", push("refs/heads/main", sha(1), false))
	process(t, e.pool, "push", push("refs/heads/main", sha(2), false))
	process(t, e.pool, "push", push("refs/heads/main", sha(1), false))
	if n := e.count(`SELECT 1 FROM change_requests WHERE status = 'pending' AND commit_sha = $1`, sha(1)); n != 1 {
		t.Fatalf("pending at the head commit = %d", n)
	}
	if e.status(sha(2)) != "superseded" || e.count(`SELECT 1 FROM change_requests WHERE status = 'pending'`) != 1 {
		t.Fatalf("the commit that is no longer the head is %q", e.status(sha(2)))
	}
	process(t, e.pool, "push", push("refs/heads/main", sha(3), false))
	process(t, e.pool, "push", admin.pushes(push("refs/heads/main", sha(1), false)))
	if e.count(`SELECT 1 FROM change_requests WHERE status = 'pending'`) != 0 || e.builds() != 1 {
		t.Fatalf("after the admin's push: pending %d builds %d", e.count(`SELECT 1 FROM change_requests WHERE status = 'pending'`), e.builds())
	}
}

// An approved request that has not applied yet must not build over a newer admin push.
func TestAdminPushSupersedesAnApplyingRequest(t *testing.T) {
	e := newEnv(t)
	admin := newPerson(t, e.pool, 5001, false)
	testdb.Member(t, e.pool, e.p1, admin.id, "admin")
	process(t, e.pool, "push", push("refs/heads/main", sha(1), false))
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE change_requests SET status = 'applying', decided_by = $1, decided_at = now() WHERE commit_sha = $2`, admin.id, sha(1)); err != nil {
		t.Fatal(err)
	}
	process(t, e.pool, "push", admin.pushes(push("refs/heads/main", sha(2), false)))
	if e.status(sha(1)) != "superseded" || e.builds() != 1 {
		t.Fatalf("older request %q, builds %d", e.status(sha(1)), e.builds())
	}
}

func TestNewerPushSupersedesThePendingOne(t *testing.T) {
	e := newEnv(t)
	process(t, e.pool, "push", push("refs/heads/main", sha(1), false))
	process(t, e.pool, "push", push("refs/heads/main", sha(2), false))
	if e.status(sha(1)) != "superseded" || e.status(sha(2)) != "pending" {
		t.Fatalf("statuses %q %q", e.status(sha(1)), e.status(sha(2)))
	}
	// Another branch is not affected.
	testdb.App(t, e.pool, e.p1, "staging", 101, "staging")
	process(t, e.pool, "push", push("refs/heads/staging", sha(3), false))
	if e.status(sha(2)) != "pending" || e.status(sha(3)) != "pending" {
		t.Fatalf("branch isolation: %q %q", e.status(sha(2)), e.status(sha(3)))
	}
}

// deliverAt stores a push delivery received at a chosen time.
func deliverAt(t *testing.T, pool *pgxpool.Pool, at time.Time, payload map[string]any) uuid.UUID {
	t.Helper()
	id := deliver(t, pool, "push", payload)
	if _, err := pool.Exec(context.Background(), `UPDATE github_deliveries SET received_at = $2 WHERE delivery_id = $1`, id, at); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOlderPushProcessedLateNeverOverwritesANewerOne(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	d1 := deliverAt(t, e.pool, now.Add(-time.Minute), push("refs/heads/main", sha(1), false))
	d2 := deliverAt(t, e.pool, now, push("refs/heads/main", sha(2), false))
	// The newer one is processed first; the older arrives late.
	if err := events.Process(context.Background(), newDeps(e.pool), d2); err != nil {
		t.Fatal(err)
	}
	if err := events.Process(context.Background(), newDeps(e.pool), d1); err != nil {
		t.Fatal(err)
	}
	if e.status(sha(2)) != "pending" || e.status(sha(1)) != "none" {
		t.Fatalf("statuses newer=%q older=%q", e.status(sha(2)), e.status(sha(1)))
	}
	if n := e.count(`SELECT 1 FROM change_requests WHERE status = 'superseded'`); n != 0 {
		t.Fatalf("the newer request was superseded")
	}
}

func TestPushesHandledAtTheSameTime(t *testing.T) {
	e := newEnv(t)
	now := time.Now()
	const n = 8
	ids := make([]uuid.UUID, n)
	for i := 0; i < n; i++ {
		ids[i] = deliverAt(t, e.pool, now.Add(time.Duration(i)*time.Second), push("refs/heads/main", sha(i+1), false))
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := n - 1; i >= 0; i-- {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- events.Process(context.Background(), newDeps(e.pool), ids[i])
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a concurrent delivery failed: %v", err)
		}
	}
	if got := e.count(`SELECT 1 FROM change_requests WHERE status = 'pending'`); got != 1 {
		t.Fatalf("pending = %d", got)
	}
	if e.status(sha(n)) != "pending" {
		t.Fatalf("the newest push is %q", e.status(sha(n)))
	}
}

func TestConnectedRepoQueuesAConfigSyncForItsProject(t *testing.T) {
	e := newEnv(t)
	p2 := testdb.Project(t, e.pool, "p2")
	testdb.App(t, e.pool, p2, "other", 101, "main")
	var src uuid.UUID
	if err := e.pool.QueryRow(context.Background(),
		`INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 101, 'main') RETURNING id`, e.p1).Scan(&src); err != nil {
		t.Fatal(err)
	}
	a := newPerson(t, e.pool, 5001, false)
	testdb.Member(t, e.pool, e.p1, a.id, "admin")
	d := process(t, e.pool, "push", a.pushes(push("refs/heads/main", sha(1), false)))

	if e.builds() != 0 || e.count(`SELECT 1 FROM change_requests WHERE project_id = $1`, e.p1) != 0 {
		t.Fatal("the connected project decides in config_sync, not in the webhook step")
	}
	var requester *uuid.UUID
	var payload string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT requested_by, payload::text FROM jobs WHERE type = 'config_sync' AND project_id = $1`, e.p1).Scan(&requester, &payload); err != nil {
		t.Fatalf("no config_sync job: %v", err)
	}
	want := fmt.Sprintf(`{"commit_sha": "%s", "delivery_id": "%s", "config_source_id": "%s"}`, sha(1), d, src)
	if requester != nil || payload != want {
		t.Fatalf("job requester %v payload %s, want %s", requester, payload, want)
	}
	// The other project on the same repo follows the not-connected rule (a is not a member there).
	if e.count(`SELECT 1 FROM change_requests WHERE project_id = $1 AND status = 'pending'`, p2) != 1 {
		t.Fatal("the other project should have a pending request")
	}
	// Another branch is not connected.
	testdb.App(t, e.pool, e.p1, "staging", 101, "staging")
	process(t, e.pool, "push", a.pushes(push("refs/heads/staging", sha(2), false)))
	if e.count(`SELECT 1 FROM jobs WHERE type = 'config_sync'`) != 1 || e.builds() != 1 {
		t.Fatalf("a push to another branch follows the not-connected rule (builds %d)", e.builds())
	}
}

// An app that is being deleted is not built by a push.
func TestPushDoesNotBuildAnAppThatIsBeingDeleted(t *testing.T) {
	e := newEnv(t)
	root := newPerson(t, e.pool, 5001, true)
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET status = 'deleting'`); err != nil {
		t.Fatal(err)
	}
	process(t, e.pool, "push", root.pushes(push("refs/heads/main", sha(1), false)))
	if e.builds() != 0 {
		t.Fatalf("builds = %d", e.builds())
	}
}
