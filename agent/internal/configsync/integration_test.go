//go:build integration

package configsync_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/configsync"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const sha1 = "1111111111111111111111111111111111111111"
const sha2 = "2222222222222222222222222222222222222222"

type env struct {
	t      *testing.T
	pool   *pgxpool.Pool
	proj   uuid.UUID
	src    uuid.UUID
	admin  uuid.UUID
	adminL string
	files  map[string]string // what the "checkout" holds
	h      *configsync.Handler
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	testdb.Installation(t, pool, 7, 101, "acme/mono")
	e := &env{t: t, pool: pool, files: map[string]string{}}
	e.proj = testdb.Project(t, pool, "proj")
	e.admin = testdb.User(t, pool, false)
	testdb.Member(t, pool, e.proj, e.admin, "admin")
	if err := pool.QueryRow(context.Background(), `SELECT login FROM users WHERE id = $1`, e.admin).Scan(&e.adminL); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO accounts (user_id, provider_id, account_id) VALUES ($1, 'github', '5001')`, e.admin); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO config_sources (project_id, repo_id, branch, connected_by) VALUES ($1, 101, 'main', $2) RETURNING id`, e.proj, e.admin).Scan(&e.src); err != nil {
		t.Fatal(err)
	}
	d := deps.Deps{Pool: pool, Q: db.New(pool), Config: config.Config{}, Log: slog.New(slog.DiscardHandler)}
	e.h = configsync.New(d)
	e.h.Read = func(_ context.Context, _ db.GetRepoForSyncRow, _, _ string) (string, func(), error) {
		dir := t.TempDir()
		for name, body := range e.files {
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return "", nil, err
			}
			if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
				return "", nil, err
			}
		}
		return dir, nil, nil
	}
	return e
}

func (e *env) count(q string, args ...any) int { return testdb.Count(e.t, e.pool, q, args...) }

// delivery stores a push delivery (sender is the given GitHub account) and returns its id.
func (e *env) delivery(sha string, senderID int64, login string, at time.Time) uuid.UUID {
	e.t.Helper()
	id := uuid.New()
	payload, _ := json.Marshal(map[string]any{
		"ref": "refs/heads/main", "after": sha, "repository": map[string]any{"id": 101},
		"head_commit": map[string]any{"message": "change things\n\nbody"},
		"sender":      map[string]any{"id": senderID, "login": login, "type": "User"},
		"pusher":      map[string]any{"name": login},
	})
	if _, err := e.pool.Exec(context.Background(),
		`INSERT INTO github_deliveries (delivery_id, event, payload, received_at) VALUES ($1, 'push', $2, $3)`, id, payload, at); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *env) run(sha string, delivery uuid.UUID) error {
	return e.runAt(sha, delivery, time.Now())
}

// runAt runs a job created at the given time (a job's identity is its creation time).
func (e *env) runAt(sha string, delivery uuid.UUID, created time.Time) error {
	p := contracts.ConfigSyncPayload{ConfigSourceID: e.src.String(), CommitSHA: sha}
	if delivery != uuid.Nil {
		p.DeliveryID = delivery.String()
	}
	b, _ := json.Marshal(p)
	return e.h.Handle(context.Background(), db.Job{
		Type: "config_sync", Payload: b, ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, CreatedAt: created,
	})
}

type srcRow struct {
	Status   string
	Problems string
	Commit   string
}

func (e *env) source() srcRow {
	var r srcRow
	var c *string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT status, problems::text, last_commit_sha FROM config_sources WHERE id = $1`, e.src).Scan(&r.Status, &r.Problems, &c); err != nil {
		e.t.Fatal(err)
	}
	if c != nil {
		r.Commit = *c
	}
	return r
}

type reqRow struct {
	Status    string
	DecidedBy *uuid.UUID
	Decided   bool
	By        *uuid.UUID
	Types     string
}

func (e *env) request(sha string) *reqRow {
	var r reqRow
	err := e.pool.QueryRow(context.Background(),
		`SELECT status, decided_by, decided_at IS NOT NULL, requested_by,
		        (SELECT string_agg(i->>'type', ',') FROM jsonb_array_elements(plan) i)
		 FROM change_requests WHERE kind = 'push' AND commit_sha = $1`, sha).Scan(&r.Status, &r.DecidedBy, &r.Decided, &r.By, &r.Types)
	if err != nil {
		return nil
	}
	return &r
}

const goodV2 = "version: 2\napps:\n  shop:\n    port: 9000\n"

func TestInvalidFileRecordsProblemsAndBuildsNothing(t *testing.T) {
	e := newEnv(t)
	testdb.App(t, e.pool, e.proj, "old", 101, "main")
	e.files["modulo.yml"] = "version: 2\napps:\n  shop:\n    env: {A: b}\n"
	d := e.delivery(sha1, 5001, e.adminL, time.Now())
	if err := e.run(sha1, d); err != nil {
		t.Fatal(err)
	}
	s := e.source()
	if s.Status != "invalid" || !strings.Contains(s.Problems, "environment variables") || s.Commit != sha1 {
		t.Fatalf("source %+v", s)
	}
	if e.request(sha1) != nil || e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 0 || e.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("an invalid file must build and request nothing")
	}
}

func TestSymlinkedFileIsRefused(t *testing.T) {
	e := newEnv(t)
	e.h.Read = func(context.Context, db.GetRepoForSyncRow, string, string) (string, func(), error) {
		dir := t.TempDir()
		if err := os.Symlink("/etc/passwd", filepath.Join(dir, "modulo.yml")); err != nil {
			return "", nil, err
		}
		return dir, nil, nil
	}
	if err := e.run(sha1, e.delivery(sha1, 5001, e.adminL, time.Now())); err != nil {
		t.Fatal(err)
	}
	s := e.source()
	if s.Status != "invalid" || !strings.Contains(s.Problems, "symlink") || strings.Contains(s.Problems, "root:") {
		t.Fatalf("source %+v", s)
	}
}

func TestAdminPushAppliesDirectly(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	if err := e.run(sha1, e.delivery(sha1, 5001, e.adminL, time.Now())); err != nil {
		t.Fatal(err)
	}
	if s := e.source(); s.Status != "ok" || s.Problems != "[]" {
		t.Fatalf("source %+v", s)
	}
	r := e.request(sha1)
	if r == nil || r.Status != "applying" || r.DecidedBy == nil || *r.DecidedBy != e.admin || !r.Decided || r.By == nil || *r.By != e.admin ||
		r.Types != "app_create,app_deploy" {
		t.Fatalf("request %+v", r)
	}
	var requester *uuid.UUID
	var payload, hash string
	if err := e.pool.QueryRow(context.Background(),
		`SELECT j.requested_by, j.payload::text, c.plan_hash FROM jobs j, change_requests c WHERE j.type = 'change_apply' AND c.commit_sha = $1`, sha1).Scan(&requester, &payload, &hash); err != nil {
		t.Fatalf("no change_apply job: %v", err)
	}
	var p contracts.ChangeApplyPayload
	_ = json.Unmarshal([]byte(payload), &p)
	if requester == nil || *requester != e.admin || p.PlanHash != hash || p.RequestID == "" {
		t.Fatalf("job %v %s", requester, payload)
	}
	if e.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("the sync must not build: change_apply does")
	}
	if e.count(`SELECT 1 FROM audit_log WHERE action = 'change.auto_approved'`) != 1 {
		t.Fatal("no audit row")
	}
	// A re-run of the same job (the worker died before marking it done) is a no-op.
	if err := e.runAt(sha1, uuid.Nil, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT 1 FROM change_requests`) != 1 || e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 1 {
		t.Fatal("a repeated sync made a second request or job")
	}
}

func TestMemberPushWaits(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	testdb.App(t, e.pool, e.proj, "existing", 101, "main")
	if err := e.run(sha1, e.delivery(sha1, 9999, "stranger", time.Now())); err != nil {
		t.Fatal(err)
	}
	r := e.request(sha1)
	if r == nil || r.Status != "pending" || r.DecidedBy != nil || r.Decided || r.By != nil || r.Types != "app_create,app_deploy,app_deploy" {
		t.Fatalf("request %+v", r)
	}
	if e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 0 {
		t.Fatal("a member's push must not apply")
	}
	// The pending request is superseded by a newer push, whoever made it.
	e.files["modulo.yml"] = "version: 2\napps:\n  shop:\n    port: 9001\n"
	if err := e.run(sha2, e.delivery(sha2, 5001, e.adminL, time.Now().Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if e.request(sha1).Status != "superseded" || e.request(sha2).Status != "applying" {
		t.Fatalf("%v %v", e.request(sha1), e.request(sha2))
	}
}

// Bypass check: a member's file that sets release keys waits like any other
// member's push; nothing is created and no release command is written.
func TestMemberPushWithReleaseKeysWaits(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = "version: 2\napps:\n  shop:\n    port: 9000\n    release: rm -rf /\n    rollback: rm -rf /\n"
	if err := e.run(sha1, e.delivery(sha1, 9999, "stranger", time.Now())); err != nil {
		t.Fatal(err)
	}
	r := e.request(sha1)
	if r == nil || r.Status != "pending" || r.DecidedBy != nil || r.Decided {
		t.Fatalf("request %+v", r)
	}
	if e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 0 {
		t.Fatal("a member's push with release keys must not apply")
	}
	if e.count(`SELECT 1 FROM apps`) != 0 || e.count(`SELECT 1 FROM release_runs`) != 0 {
		t.Fatal("a waiting push created an app or a release run")
	}
}

// Bypass check: a version 1 file is not a spec, so the sync never reads or writes
// the release columns of an existing app and runs no release.
func TestVersionOneFileLeavesTheReleaseColumnsAlone(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = "version: 1\ndatabases:\n  postgres:\n"
	app := testdb.App(t, e.pool, e.proj, "existing", 101, "main")
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE apps SET release_command = 'npm run migrate', release_timeout_seconds = 90, rollback_command = 'npm run down' WHERE id = $1`, app); err != nil {
		t.Fatal(err)
	}
	if err := e.run(sha1, e.delivery(sha1, 5001, e.adminL, time.Now())); err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT 1 FROM apps WHERE id = $1 AND release_command = 'npm run migrate' AND release_timeout_seconds = 90 AND rollback_command = 'npm run down' AND managed_fields = '{}'`, app) != 1 {
		t.Fatal("a version 1 file changed an app's release columns or ownership")
	}
	if e.count(`SELECT 1 FROM release_runs`) != 0 || e.count(`SELECT 1 FROM release_snapshots`) != 0 {
		t.Fatal("the sync ran a release")
	}
}

func TestMissingFileStillDeploysAndRemovesNothing(t *testing.T) {
	e := newEnv(t)
	app := testdb.App(t, e.pool, e.proj, "existing", 101, "main")
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE apps SET config_source_id = $2, managed_fields = ARRAY['port'] WHERE id = $1`, app, e.src); err != nil {
		t.Fatal(err)
	}
	if err := e.run(sha1, e.delivery(sha1, 9999, "stranger", time.Now())); err != nil {
		t.Fatal(err)
	}
	if s := e.source(); s.Status != "missing" || s.Commit != sha1 {
		t.Fatalf("source %+v", s)
	}
	r := e.request(sha1)
	if r == nil || r.Types != "note,app_deploy" {
		t.Fatalf("request %+v", r)
	}
	if e.count(`SELECT 1 FROM apps`) != 1 {
		t.Fatal("an app was removed")
	}
}

func TestVersionOneFileIsNotASpec(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = "version: 1\ndatabases:\n  postgres:\n"
	testdb.App(t, e.pool, e.proj, "existing", 101, "main")
	if err := e.run(sha1, e.delivery(sha1, 5001, e.adminL, time.Now())); err != nil {
		t.Fatal(err)
	}
	if s := e.source(); s.Status != "missing" || !strings.Contains(s.Problems, "version 1") {
		t.Fatalf("source %+v", s)
	}
	r := e.request(sha1)
	if r == nil || r.Status != "applying" || r.Types != "note,app_deploy" {
		t.Fatalf("request %+v", r)
	}
	if e.count(`SELECT 1 FROM databases`) != 0 {
		t.Fatal("a version 1 file created a database during the sync")
	}
}

func TestAdminPushWithAProblemIsNotApplied(t *testing.T) {
	e := newEnv(t)
	// "shop" already exists in another project: a name clash.
	other := testdb.Project(t, e.pool, "other")
	testdb.Installation(t, e.pool, 8, 999, "acme/else")
	testdb.App(t, e.pool, other, "shop", 999, "main")
	e.files["modulo.yml"] = goodV2
	if err := e.run(sha1, e.delivery(sha1, 5001, e.adminL, time.Now())); err != nil {
		t.Fatal(err)
	}
	s := e.source()
	if s.Status != "invalid" || !strings.Contains(s.Problems, "already taken") || strings.Contains(s.Problems, "elsewhere") {
		t.Fatalf("source %+v", s)
	}
	if e.request(sha1) != nil || e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 0 {
		t.Fatal("an admin's push with a problem must not be applied")
	}
	// A member's request keeps the problem in its plan, so the approver sees it.
	if err := e.run(sha2, e.delivery(sha2, 9999, "stranger", time.Now().Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha2); r == nil || r.Status != "pending" || !strings.HasPrefix(r.Types, "problem") {
		t.Fatalf("request %+v", r)
	}
}

func TestConnectTimeSyncUsesConnectedByAndRechecksTheirRole(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	// Still an admin: applies directly.
	if err := e.run(sha1, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha1); r == nil || r.Status != "applying" || *r.DecidedBy != e.admin {
		t.Fatalf("request %+v", r)
	}
	// connected_by loses the admin role: a later connect-time sync waits.
	if _, err := e.pool.Exec(context.Background(), `UPDATE memberships SET role = 'developer' WHERE user_id = $1`, e.admin); err != nil {
		t.Fatal(err)
	}
	if err := e.run(sha2, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha2); r == nil || r.Status != "pending" || r.DecidedBy != nil {
		t.Fatalf("request %+v", r)
	}
	// connected_by gone (account deleted): still a member, never an admin.
	if _, err := e.pool.Exec(context.Background(), `UPDATE config_sources SET connected_by = NULL WHERE id = $1`, e.src); err != nil {
		t.Fatal(err)
	}
	sha3 := strings.Repeat("3", 40)
	if err := e.run(sha3, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha3); r == nil || r.Status != "pending" || r.By != nil {
		t.Fatalf("request %+v", r)
	}
	// A blocked connected_by is a member too.
	if _, err := e.pool.Exec(context.Background(), `UPDATE config_sources SET connected_by = $2 WHERE id = $1`, e.src, e.admin); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `UPDATE memberships SET role = 'admin' WHERE user_id = $1`, e.admin); err != nil {
		t.Fatal(err)
	}
	testdb.Block(t, e.pool, e.admin)
	sha4 := strings.Repeat("4", 40)
	if err := e.run(sha4, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	if r := e.request(sha4); r == nil || r.Status != "pending" {
		t.Fatalf("request %+v", r)
	}
}

func TestSyncOfACommitThatIsNoLongerNewestIsSkipped(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	now := time.Now()
	older := e.delivery(sha1, 5001, e.adminL, now.Add(-time.Minute))
	e.delivery(sha2, 5001, e.adminL, now)
	if err := e.run(sha1, older); err != nil {
		t.Fatal(err)
	}
	if e.request(sha1) != nil || e.source().Commit != "" || e.source().Status != "waiting" {
		t.Fatalf("a stale sync wrote something: %+v", e.source())
	}
}

func TestSourceThatWasDisconnectedIsIgnored(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	d := e.delivery(sha1, 5001, e.adminL, time.Now())
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM config_sources WHERE id = $1`, e.src); err != nil {
		t.Fatal(err)
	}
	if err := e.run(sha1, d); err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT 1 FROM change_requests`) != 0 {
		t.Fatal("request for a disconnected source")
	}
}

func TestUnreachableRepoIsRecordedNotRetried(t *testing.T) {
	e := newEnv(t)
	e.h.Read = func(context.Context, db.GetRepoForSyncRow, string, string) (string, func(), error) {
		return "", nil, configsync.ErrUnreachable
	}
	if err := e.run(sha1, e.delivery(sha1, 5001, e.adminL, time.Now())); err != nil {
		t.Fatal(err)
	}
	if s := e.source(); s.Status != "invalid" || !strings.Contains(s.Problems, "cannot read this repository") {
		t.Fatalf("%+v", s)
	}
}

func (e *env) open() int {
	return e.count(`SELECT 1 FROM change_requests WHERE status IN ('pending', 'applying')`)
}

func TestTheSameSyncJobRunTwiceRecordsOnce(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	d := e.delivery(sha1, 5001, e.adminL, time.Now().Add(-time.Minute))
	for i := 0; i < 2; i++ {
		if err := e.runAt(sha1, d, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if e.count(`SELECT 1 FROM change_requests`) != 1 || e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 1 {
		t.Fatal("a re-run of the same delivery's job made a second request or job")
	}
	at := time.Now()
	sha3 := strings.Repeat("3", 40)
	for i := 0; i < 2; i++ {
		if err := e.runAt(sha3, uuid.Nil, at); err != nil {
			t.Fatal(err)
		}
	}
	if e.count(`SELECT 1 FROM change_requests WHERE commit_sha = $1`, sha3) != 1 {
		t.Fatal("a re-run of the same connect job made a second request")
	}
}

func TestConnectAtACommitThatAlreadyHasAPendingRequest(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO change_requests (project_id, kind, repo_id, branch, commit_sha, plan_hash)
		VALUES ($1, 'push', 101, 'main', $2, repeat('a', 64))`, e.proj, sha1); err != nil {
		t.Fatal(err)
	}
	if err := e.run(sha1, uuid.Nil); err != nil {
		t.Fatal(err)
	}
	var old, now int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE status = 'superseded'), count(*) FILTER (WHERE status = 'applying' AND decided_by = $1) FROM change_requests`, e.admin).Scan(&old, &now)
	if old != 1 || now != 1 {
		t.Fatalf("superseded %d, applying as the connector %d", old, now)
	}
	if e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply' AND requested_by = $1`, e.admin) != 1 {
		t.Fatal("the file was not applied as the connector")
	}
}

func TestReconnectAtTheSameHeadIsDecidedAfresh(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	if err := e.runAt(sha1, uuid.Nil, time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := e.runAt(sha1, uuid.Nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if e.count(`SELECT 1 FROM change_requests WHERE commit_sha = $1`, sha1) != 2 || e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 2 {
		t.Fatal("a reconnect at the same head was dropped as a duplicate")
	}
}

func TestForcePushBackOnAConnectedRepo(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = goodV2
	run := func(sha string, sender int64, login string, at time.Time) {
		t.Helper()
		if err := e.run(sha, e.delivery(sha, sender, login, at)); err != nil {
			t.Fatal(err)
		}
	}
	run(sha1, 9999, "stranger", time.Now())
	run(sha2, 9999, "stranger", time.Now())
	run(sha1, 9999, "stranger", time.Now())
	var atA, pending int
	_ = e.pool.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE commit_sha = $1), count(*) FROM change_requests WHERE status = 'pending'`, sha1).Scan(&atA, &pending)
	if atA != 1 || pending != 1 {
		t.Fatalf("pending at A %d, pending %d", atA, pending)
	}
	run(sha2, 5001, e.adminL, time.Now())
	if e.open() != 1 || e.count(`SELECT 1 FROM change_requests WHERE status = 'applying' AND commit_sha = $1`, sha2) != 1 {
		t.Fatalf("after the admin's force push: %d open", e.open())
	}
}
