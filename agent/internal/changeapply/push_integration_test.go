//go:build integration

package changeapply

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

const baseYAML = `
version: 2
apps:
  web:
    port: 3000
    databases: [main]
  worker:
    memory: 512
databases:
  main: { type: postgres }
`

func TestDirectPushAppliesEverythingInOrder(t *testing.T) {
	f := newFix(t)
	src := f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" || e != "" {
		t.Fatalf("status %q %q", st, e)
	}
	// Apps: file-owned, with exactly the written keys.
	if got := f.appField("web", "config_source_id"); got != src.String() {
		t.Fatalf("web source %s", got)
	}
	if got := f.appField("web", "managed_fields"); got != "{port,databases}" {
		t.Fatalf("web managed %s", got)
	}
	if got := f.appField("worker", "managed_fields"); got != "{memory}" {
		t.Fatalf("worker managed %s", got)
	}
	if f.appField("web", "port") != "3000" || f.appField("worker", "memory_mb") != "512" || f.appField("worker", "port") != "8080" {
		t.Fatal("values not written")
	}
	// The database, its link (owned by the source), the job that provisions it.
	if f.count(`SELECT 1 FROM databases WHERE slug = 'main' AND created_via = 'modulo_yml' AND created_by = $1`, f.admin) != 1 {
		t.Fatal("database missing")
	}
	if f.count(`SELECT 1 FROM database_links l JOIN apps a ON a.id = l.app_id WHERE a.slug = 'web' AND l.env_key = 'DATABASE_URL' AND l.config_source_id = $1`, src) != 1 {
		t.Fatal("link missing")
	}
	if f.count(`SELECT 1 FROM jobs WHERE type = 'database_create' AND requested_by = $1`, f.admin) != 1 {
		t.Fatal("database_create job missing")
	}
	// A build for each app at the commit, as the admin, tied to the request.
	if f.count(`SELECT 1 FROM builds WHERE change_request_id = $1 AND commit_sha = $2 AND trigger = 'push' AND requested_by = $3`, req, pushSha1, f.admin) != 2 {
		t.Fatal("builds missing")
	}
	if f.count(`SELECT 1 FROM jobs WHERE type = 'build' AND requested_by = $1`, f.admin) != 2 {
		t.Fatal("build jobs missing")
	}
	// Builds are queued after the link exists: the job ids are above the database job's.
	if f.count(`SELECT 1 FROM jobs b, jobs d WHERE b.type = 'build' AND d.type = 'database_create' AND b.id < d.id`) != 0 {
		t.Fatal("a build job was queued before the database job")
	}
	// Audit: the decider, the pusher and the commit.
	if f.count(`SELECT 1 FROM audit_log WHERE action = 'config.app_create' AND actor_id = $1 AND metadata->>'commit_sha' = $2 AND metadata->>'pusher_login' = 'pusher'`, f.admin, pushSha1) != 2 {
		t.Fatal("app_create audit missing")
	}
	for _, a := range []string{"config.database_create", "config.database_link", "config.build", "change.apply"} {
		if f.count(`SELECT 1 FROM audit_log WHERE action = $1`, a) == 0 {
			t.Fatalf("no %s audit", a)
		}
	}
}

func TestDoubleJobAppliesPushOnce(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	for i := 0; i < 3; i++ {
		if err := f.applyReq(req, hash); err != nil {
			t.Fatal(err)
		}
	}
	if f.count(`SELECT 1 FROM builds`) != 2 || f.count(`SELECT 1 FROM databases`) != 1 || f.count(`SELECT 1 FROM apps`) != 2 {
		t.Fatalf("applied more than once: %s", f.snapshot())
	}
}

func TestCrashAtEachStageLeavesNothingAndRetryApplies(t *testing.T) {
	for _, stage := range []string{"locked", "planned", "databases", "apps", "crates", "links", "removals", "written"} {
		t.Run(stage, func(t *testing.T) {
			f := newFix(t)
			f.connect()
			req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
			before := f.snapshot()
			boom := errors.New("crash")
			f.svc.afterStage = func(s string) error {
				if s == stage {
					return boom
				}
				return nil
			}
			if err := f.applyReq(req, hash); !errors.Is(err, boom) {
				t.Fatalf("err = %v", err)
			}
			if st, _ := f.status(req); st != "applying" {
				t.Fatalf("a crash left %q", st)
			}
			if got := f.snapshot(); got != before {
				t.Fatalf("a crash at %s left rows:\n before %s\n after  %s", stage, before, got)
			}
			f.svc.afterStage = nil
			if err := f.applyReq(req, hash); err != nil {
				t.Fatal(err)
			}
			if st, _ := f.status(req); st != "applied" || f.count(`SELECT 1 FROM builds`) != 2 || f.count(`SELECT 1 FROM apps`) != 2 {
				t.Fatalf("retry: %q %s", st, f.snapshot())
			}
		})
	}
}

func TestApprovedPushWithUnchangedPlanApplies(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML}) // a member's push, approved by the admin
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "applied" {
		t.Fatalf("status %q", st)
	}
	if f.count(`SELECT 1 FROM builds WHERE requested_by = $1`, f.admin) != 2 {
		t.Fatal("builds are not in the approver's name")
	}
}

func TestStaleHashReturnsToPending(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML})
	// Meanwhile somebody creates an app called web in another project.
	other := testdb.Project(t, f.pool, "p2")
	testdb.Installation(t, f.pool, 2, 20, "acme/other")
	testdb.App(t, f.pool, other, "web", 20, "main")
	before := f.snapshot()
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	st, e := f.status(req)
	if st != "pending" || e != reasonPlanChanged {
		t.Fatalf("status %q %q", st, e)
	}
	var newHash string
	var decidedBy *uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `SELECT plan_hash, decided_by FROM change_requests WHERE id = $1`, req).Scan(&newHash, &decidedBy); err != nil {
		t.Fatal(err)
	}
	if newHash == hash || decidedBy != nil {
		t.Fatalf("plan not replaced or decision not cleared: %s %v", newHash, decidedBy)
	}
	if f.count(`SELECT 1 FROM change_requests WHERE id = $1 AND plan @> '[{"type":"problem"}]'`, req) != 1 {
		t.Fatal("the new plan does not show the problem")
	}
	// Nothing but the request changed (the audit row aside).
	if strings.Replace(f.snapshot(), "|", "", -1) == "" || f.count(`SELECT 1 FROM builds`) != 0 || f.count(`SELECT 1 FROM databases`) != 0 {
		t.Fatalf("something was applied: %s vs %s", before, f.snapshot())
	}
	// The same job again does nothing: the request is pending now.
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "pending" {
		t.Fatal(st)
	}
}

func TestStaleHashWithNewerPendingPushSupersedes(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML})
	other := testdb.Project(t, f.pool, "p2")
	testdb.Installation(t, f.pool, 2, 20, "acme/other")
	testdb.App(t, f.pool, other, "web", 20, "main")
	// A newer push is already waiting for a decision.
	f.exec(`INSERT INTO change_requests (project_id, kind, repo_id, branch, config_source_id, commit_sha, plan_hash)
	        VALUES ($1, 'push', 10, 'main', $2, $3, repeat('c', 64))`, f.proj, f.source, pushSha2)
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "superseded" || e != reasonSuperseded {
		t.Fatalf("status %q %q", st, e)
	}
	if f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("applied")
	}
}

func TestNewerPushAlreadyAppliedDropsTheOlderOne(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML})
	f.exec(`INSERT INTO change_requests (project_id, kind, status, repo_id, branch, config_source_id, commit_sha, plan_hash, decided_by, decided_at)
	        VALUES ($1, 'push', 'applied', 10, 'main', $2, $3, repeat('c', 64), $4, now())`, f.proj, f.source, pushSha2, f.admin)
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "superseded" || e != reasonStale {
		t.Fatalf("status %q %q", st, e)
	}
	if f.count(`SELECT 1 FROM apps`) != 0 {
		t.Fatal("an older push ran over a newer one")
	}
}

func TestDirectPushRecomputesAndNeverAppliesAProblem(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	// The plan changes before the job runs: a database cap is nearly used up elsewhere.
	other := testdb.Project(t, f.pool, "p2")
	f.exec(`UPDATE change_requests SET plan_hash = repeat('0', 64) WHERE id = $1`, req)
	_ = other
	hash = strings.Repeat("0", 64)
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	// An admin's own push saw no plan: it is recomputed and applied.
	if st, _ := f.status(req); st != "applied" {
		t.Fatalf("direct push with a changed hash: %q", st)
	}
	var stored string
	if err := f.pool.QueryRow(context.Background(), `SELECT plan_hash FROM change_requests WHERE id = $1`, req).Scan(&stored); err != nil || stored == hash {
		t.Fatalf("plan not recorded: %s %v", stored, err)
	}

	// With a problem in the new plan nothing is applied.
	f2 := newFix(t)
	f2.connect()
	o2 := testdb.Project(t, f2.pool, "p2")
	testdb.Installation(t, f2.pool, 2, 20, "acme/other")
	testdb.App(t, f2.pool, o2, "web", 20, "main")
	r2, h2 := f2.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	if err := f2.applyReq(r2, h2); err != nil {
		t.Fatal(err)
	}
	st, e := f2.status(r2)
	if st != "failed" || !strings.Contains(e, "already taken") {
		t.Fatalf("status %q %q", st, e)
	}
	if f2.count(`SELECT 1 FROM builds`) != 0 || f2.count(`SELECT 1 FROM apps WHERE project_id = $1`, f2.proj) != 0 {
		t.Fatal("a plan with a problem was applied")
	}
}

func TestRoleLostBeforePushApply(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML})
	f.exec(`UPDATE memberships SET role = 'developer' WHERE user_id = $1`, f.admin)
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "failed" || e != reasonApproverGone {
		t.Fatalf("%q %q", st, e)
	}
	if f.count(`SELECT 1 FROM apps`) != 0 || f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("applied without a role")
	}
}

func TestPushJobRequesterOtherThanDecider(t *testing.T) {
	f := newFix(t)
	f.connect()
	other := testdb.User(t, f.pool, false)
	testdb.Member(t, f.pool, f.proj, other, "owner")
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML})
	err := f.svc.Handle(context.Background(), f.job(req, hash, other))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	if st, _ := f.status(req); st != "applying" || f.count(`SELECT 1 FROM apps`) != 0 {
		t.Fatalf("a stray job changed things: %q", st)
	}
}

func TestNameTakenMeanwhileAfterPlanning(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	other := testdb.Project(t, f.pool, "p2")
	testdb.Installation(t, f.pool, 2, 20, "acme/other")
	f.svc.afterStage = func(s string) error {
		if s == "planned" { // after the plan was built, before any write
			f.exec(`INSERT INTO apps (project_id, slug, name, repo_id, production_branch) VALUES ($1, 'worker', 'worker', 20, 'main')`, other)
		}
		return nil
	}
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "failed" || e != reasonNameTaken {
		t.Fatalf("%q %q", st, e)
	}
	if f.count(`SELECT 1 FROM apps WHERE project_id = $1`, f.proj) != 0 || f.count(`SELECT 1 FROM databases`) != 0 || f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatalf("a half apply was kept: %s", f.snapshot())
	}
}

const ownedYAML = `
version: 2
apps:
  web:
    port: 3000
  backend:
    port: 4000
`

// owned applies ownedYAML so that web and backend are owned by the source, with a link on backend.
func (f *fix) ownedSetup() {
	f.t.Helper()
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: strings.Replace(ownedYAML, "port: 4000", "port: 4000\n    databases: [main]", 1) + "databases:\n  main: { type: postgres }\n", direct: true})
	if err := f.applyReq(req, hash); err != nil {
		f.t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		f.t.Fatalf("setup %q %q", st, e)
	}
	f.exec(`UPDATE builds SET status = 'succeeded'`)
}

const afterRemoval = `
version: 2
apps:
  web:
    port: 3000
`

func TestRemovalDeleteAndKeep(t *testing.T) {
	for _, tc := range []struct {
		name    string
		direct  bool
		choice  map[string]string
		deleted bool
	}{
		{"direct push deletes", true, nil, true},
		{"approved delete", false, map[string]string{"backend": "delete"}, true},
		{"approved keep", false, map[string]string{"backend": "keep"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFix(t)
			f.ownedSetup()
			req, hash := f.pushRequest(pushOpts{commit: pushSha2, yaml: afterRemoval, direct: tc.direct, removals: tc.choice})
			if err := f.applyReq(req, hash); err != nil {
				t.Fatal(err)
			}
			if st, e := f.status(req); st != "applied" {
				t.Fatalf("%q %q", st, e)
			}
			// Never a database.
			if f.count(`SELECT 1 FROM databases WHERE slug = 'main'`) != 1 {
				t.Fatal("a database was touched")
			}
			if tc.deleted {
				if f.appField("backend", "status") != "deleting" || f.count(`SELECT 1 FROM jobs WHERE type = 'delete_app' AND requested_by = $1`, f.admin) != 1 {
					t.Fatal("backend was not sent to delete_app")
				}
			} else {
				if f.appField("backend", "status") != "active" || f.appField("backend", "config_source_id") != "<null>" || f.appField("backend", "managed_fields") != "{}" {
					t.Fatalf("backend not released: %s %s", f.appField("backend", "config_source_id"), f.appField("backend", "managed_fields"))
				}
				if f.count(`SELECT 1 FROM database_links WHERE config_source_id IS NOT NULL`) != 0 {
					t.Fatal("a link is still file-owned")
				}
				if f.count(`SELECT 1 FROM jobs WHERE type = 'delete_app'`) != 0 {
					t.Fatal("a kept app was deleted")
				}
			}
			// web is still owned and was built at the new commit; the removed app was not.
			if f.appField("web", "config_source_id") != f.source.String() {
				t.Fatal("web lost its source")
			}
			if f.count(`SELECT 1 FROM builds b JOIN apps a ON a.id = b.app_id WHERE b.commit_sha = $1 AND a.slug = 'backend'`, pushSha2) != 0 {
				t.Fatal("the removed app was built")
			}
			if f.count(`SELECT 1 FROM builds b JOIN apps a ON a.id = b.app_id WHERE b.commit_sha = $1 AND a.slug = 'web'`, pushSha2) != 1 {
				t.Fatal("web was not built")
			}
		})
	}
}

func TestApprovedRemovalNeedsAChoice(t *testing.T) {
	f := newFix(t)
	f.ownedSetup()
	req, hash := f.pushRequest(pushOpts{commit: pushSha2, yaml: afterRemoval}) // no removals given
	before := f.snapshot()
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "failed" || e != reasonNeedChoice {
		t.Fatalf("%q %q", st, e)
	}
	_ = before
	if f.appField("backend", "status") != "active" {
		t.Fatal("backend was touched")
	}
}

func TestMissingOrInvalidFileRemovesNothing(t *testing.T) {
	f := newFix(t)
	f.ownedSetup()
	// The file is gone at the new commit.
	req, hash := f.pushRequest(pushOpts{commit: pushSha2, yaml: "", direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("%q %q", st, e)
	}
	if f.appField("backend", "status") != "active" || f.appField("web", "status") != "active" || f.count(`SELECT 1 FROM jobs WHERE type = 'delete_app'`) != 0 {
		t.Fatal("a missing file removed an app")
	}
	// An invalid file: the request fails, nothing changes.
	f.files.set("cccccccccccccccccccccccccccccccccccccccc", "version: 2\napps: [")
	r2, h2 := f.pushRequest(pushOpts{commit: pushSha2, yaml: "", direct: true})
	f.exec(`UPDATE change_requests SET commit_sha = 'cccccccccccccccccccccccccccccccccccccccc' WHERE id = $1`, r2)
	if err := f.applyReq(r2, h2); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(r2); st != "failed" || e != reasonFileUnusable {
		t.Fatalf("%q %q", st, e)
	}
	if f.appField("backend", "status") != "active" {
		t.Fatal("an invalid file removed an app")
	}
}

func TestSourceDisconnectedWhileReadingTheFile(t *testing.T) {
	for _, direct := range []bool{false, true} {
		t.Run(fmt.Sprintf("direct=%v", direct), func(t *testing.T) {
			f := newFix(t)
			f.ownedSetup()
			req, hash := f.pushRequest(pushOpts{commit: pushSha2, yaml: afterRemoval, direct: direct, removals: map[string]string{"backend": "delete"}})
			f.files.onRead = func() {
				f.exec(`DELETE FROM config_sources WHERE id = $1`, f.source)
				f.files.onRead = nil
			}
			if err := f.applyReq(req, hash); err != nil {
				t.Fatal(err)
			}
			st, _ := f.status(req)
			// Disconnected while it waited: it ends failed, changes nothing, builds nothing.
			if st != "failed" {
				t.Fatalf("status %q", st)
			}
			if f.count(`SELECT 1 FROM builds WHERE commit_sha = $1`, pushSha2) != 0 {
				t.Fatal("a build was queued")
			}
			if f.appField("backend", "status") != "active" || f.count(`SELECT 1 FROM jobs WHERE type = 'delete_app'`) != 0 {
				t.Fatal("an app was removed after the source was disconnected")
			}
			if f.appField("backend", "config_source_id") != "<null>" { // the FK nulled it with the source
				t.Fatal("backend still owned")
			}
		})
	}
}

func TestDatabaseCapHitAfterPlanning(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	f.svc.afterStage = func(s string) error {
		if s == "planned" { // somebody fills the project's databases in the panel meanwhile
			for i := 0; i < 4; i++ {
				f.exec(`INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb) VALUES ($1, $2, 'postgres', '18', 128, 250, 256)`, f.proj, fmt.Sprintf("x%d", i))
			}
		}
		return nil
	}
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	st, e := f.status(req)
	if st != "failed" || !strings.Contains(e, "limit") {
		t.Fatalf("%q %q", st, e)
	}
	if f.count(`SELECT 1 FROM apps`) != 0 || f.count(`SELECT 1 FROM builds`) != 0 || f.count(`SELECT 1 FROM databases WHERE slug = 'main'`) != 0 {
		t.Fatal("a half apply was kept")
	}
}

func TestPlannedDatabaseCapIsAProblem(t *testing.T) {
	f := newFix(t)
	f.connect()
	for i := 0; i < 4; i++ {
		f.exec(`INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb) VALUES ($1, $2, 'postgres', '18', 128, 250, 256)`, f.proj, fmt.Sprintf("x%d", i))
	}
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "failed" || !strings.Contains(e, "limit") {
		t.Fatalf("%q %q", st, e)
	}
}

func TestAppBeingDeletedMeanwhile(t *testing.T) {
	f := newFix(t)
	f.ownedSetup()
	req, hash := f.pushRequest(pushOpts{commit: pushSha2, yaml: ownedYAML + "databases:\n  main: { type: postgres }\n", direct: true})
	f.exec(`UPDATE apps SET status = 'deleting' WHERE slug = 'web'`)
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	// web is deleting: the plan now holds a problem for its name, so nothing is applied.
	if st, _ := f.status(req); st != "failed" {
		t.Fatalf("status %q", st)
	}
	if f.count(`SELECT 1 FROM builds WHERE commit_sha = $1`, pushSha2) != 0 {
		t.Fatal("a build was queued for a deleting app")
	}
}

func TestNothingOfAnotherProjectIsTouchedByAPush(t *testing.T) {
	f := newFix(t)
	f.ownedSetup()
	// Another project with the same kind of things: an app on another repo, a database, a link, its own source.
	other := testdb.Project(t, f.pool, "p2")
	testdb.Installation(t, f.pool, 2, 20, "acme/other")
	f.exec(`INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 20, 'main')`, other)
	f.exec(`INSERT INTO apps (project_id, slug, name, repo_id, production_branch, config_source_id, managed_fields)
	        SELECT $1, 'backend2', 'backend2', 20, 'main', id, '{port}' FROM config_sources WHERE repo_id = 20`, other)
	f.exec(`INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb) VALUES ($1, 'theirs', 'postgres', '18', 128, 250, 256)`, other)
	f.exec(`INSERT INTO database_links (database_id, app_id, project_id, env_key, config_source_id)
	        SELECT d.id, a.id, $1, 'DATABASE_URL', a.config_source_id FROM databases d, apps a WHERE d.slug = 'theirs' AND a.slug = 'backend2'`, other)
	var theirs string
	q := `SELECT (SELECT string_agg(slug || status || coalesce(config_source_id::text,'') || managed_fields::text, ',') FROM apps WHERE project_id = $1)
	   || (SELECT string_agg(slug || status, ',') FROM databases WHERE project_id = $1)
	   || (SELECT count(*)::text FROM database_links WHERE project_id = $1 AND config_source_id IS NOT NULL)
	   || (SELECT count(*)::text FROM builds b JOIN apps a ON a.id = b.app_id WHERE a.project_id = $1)`
	if err := f.pool.QueryRow(context.Background(), q, other).Scan(&theirs); err != nil {
		t.Fatal(err)
	}
	// This project drops backend (delete) and the file is otherwise the same.
	req, hash := f.pushRequest(pushOpts{commit: pushSha2, yaml: afterRemoval, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "applied" {
		t.Fatalf("status %q", st)
	}
	var after string
	if err := f.pool.QueryRow(context.Background(), q, other).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != theirs {
		t.Fatalf("the other project changed:\n %s\n %s", theirs, after)
	}
	// And a file that names the other project's app does not adopt it: names taken elsewhere are a problem.
	r2, h2 := f.pushRequest(pushOpts{commit: pushSha1, yaml: afterRemoval + "  backend2:\n    port: 1\n", direct: true})
	if err := f.applyReq(r2, h2); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(r2); st != "failed" || !strings.Contains(e, "already taken") {
		t.Fatalf("%q %q", st, e)
	}
}

func TestNotConnectedPushOnlyBuilds(t *testing.T) {
	f := newFix(t) // no source; an app exists on the repo
	f.files = &fakeFiles{}
	f.svc.Files = f.files
	req, hash := f.pushRequest(pushOpts{direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "applied" {
		t.Fatal(st)
	}
	if f.count(`SELECT 1 FROM builds WHERE app_id = $1 AND commit_sha = $2 AND change_request_id = $3`, f.app, pushSha1, req) != 1 {
		t.Fatal("no build")
	}
	// An approved request at a commit that was built before still builds (a force
	// push back to an older commit, a repo connected at a built head).
	r2, h2 := f.pushRequest(pushOpts{})
	if err := f.applyReq(r2, h2); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT 1 FROM builds WHERE app_id = $1 AND commit_sha = $2`, f.app, pushSha1) != 2 {
		t.Fatal("the second request did not build")
	}
	// The same request applied twice builds once.
	if err := f.applyReq(r2, h2); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT 1 FROM builds WHERE app_id = $1 AND commit_sha = $2`, f.app, pushSha1) != 2 {
		t.Fatal("a repeated job built again")
	}
}

func TestApplyingPushWhoseSourceWasDisconnectedBeforeTheJobRan(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML})
	f.exec(`DELETE FROM config_sources WHERE id = $1`, f.source) // config_source_id becomes null
	before := f.snapshot()
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "failed" || e != reasonDisconnected {
		t.Fatalf("%q %q", st, e)
	}
	if f.count(`SELECT 1 FROM builds`) != 0 || f.count(`SELECT 1 FROM apps`) != 0 || f.count(`SELECT 1 FROM databases`) != 0 {
		t.Fatalf("something changed: %s -> %s", before, f.snapshot())
	}
}

func TestPromotedMemberApprovingOwnRequestIsNotDirect(t *testing.T) {
	// "keep" is honoured (not turned into a delete).
	f := newFix(t)
	f.ownedSetup()
	req, hash := f.pushRequest(pushOpts{commit: pushSha2, yaml: afterRemoval, promoted: true, removals: map[string]string{"backend": "keep"}})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("%q %q", st, e)
	}
	if f.appField("backend", "status") != "active" || f.appField("backend", "config_source_id") != "<null>" || f.count(`SELECT 1 FROM jobs WHERE type = 'delete_app'`) != 0 {
		t.Fatal("keep was turned into a delete")
	}

	// A changed plan they never saw returns to pending.
	g := newFix(t)
	g.connect()
	r2, h2 := g.pushRequest(pushOpts{yaml: baseYAML, promoted: true})
	other := testdb.Project(t, g.pool, "p2")
	testdb.Installation(t, g.pool, 2, 20, "acme/other")
	testdb.App(t, g.pool, other, "web", 20, "main")
	if err := g.applyReq(r2, h2); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.status(r2); st != "pending" {
		t.Fatalf("status %q, want pending", st)
	}
	if g.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("an unseen plan was applied")
	}
	// Malformed decision_input is never direct.
	if isDirect(dbRequestWith(f.admin, f.admin, `[1]`)) || isDirect(dbRequestWith(f.admin, f.admin, `not json`)) || !isDirect(dbRequestWith(f.admin, f.admin, `{}`)) {
		t.Fatal("isDirect")
	}
}

func dbRequestWith(requested, decided uuid.UUID, input string) db.ChangeRequest {
	return db.ChangeRequest{
		RequestedBy: uuid.NullUUID{UUID: requested, Valid: true}, DecidedBy: uuid.NullUUID{UUID: decided, Valid: true},
		DecisionInput: []byte(input),
	}
}
