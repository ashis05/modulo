//go:build integration

package changeapply

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Crates in modulo.yml. Garage is not needed here (the jobs are only
// queued); agent/internal/cratemgr/yml_integration_test.go runs them for real.

const cratesYAML = `
version: 2
apps:
  web:
    port: 3000
    crates: [uploads, exports]
  worker:
    crates: [exports]
crates:
  uploads: {}
  exports:
    quota_mb: 2048
    env_prefix: EXPORTS_S3_
`

func (f *fix) crateRow(slug string) (status, via, quota, source string) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT status, created_via, quota_mb::text, coalesce((SELECT slug FROM apps WHERE id = source_app_id), '') FROM buckets WHERE slug = $1`, slug).Scan(&status, &via, &quota, &source); err != nil {
		f.t.Fatalf("crate %s: %v", slug, err)
	}
	return
}

func TestDirectPushCreatesAndLinksCrates(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: cratesYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("status %q %q", st, e)
	}
	for slug, want := range map[string][3]string{"uploads": {"5120", "web"}, "exports": {"2048", "web"}} {
		st, via, quota, src := f.crateRow(slug)
		if st != "creating" || via != "modulo_yml" || quota != want[0] || src != want[1] {
			t.Fatalf("%s: %s %s %s %s", slug, st, via, quota, src)
		}
	}
	// Three links, pending, with the prefixes of the file, never a key.
	for _, l := range [][3]string{{"web", "uploads", "S3_"}, {"web", "exports", "EXPORTS_S3_"}, {"worker", "exports", "EXPORTS_S3_"}} {
		if f.count(`SELECT 1 FROM bucket_links l JOIN apps a ON a.id = l.app_id JOIN buckets b ON b.id = l.bucket_id
WHERE a.slug = $1 AND b.slug = $2 AND l.env_prefix = $3 AND l.status = 'pending' AND l.sealed_secret IS NULL AND l.created_by = $4`, l[0], l[1], l[2], f.admin) != 1 {
			t.Fatalf("link %v missing", l)
		}
	}
	if f.appField("web", "managed_fields") != "{port,crates}" || f.appField("worker", "managed_fields") != "{crates}" {
		t.Fatalf("managed: %s %s", f.appField("web", "managed_fields"), f.appField("worker", "managed_fields"))
	}
	// Jobs: one create per crate, one link per link, all as the approver, all before the builds.
	if f.count(`SELECT 1 FROM jobs WHERE type = 'crate_create' AND requested_by = $1`, f.admin) != 2 ||
		f.count(`SELECT 1 FROM jobs WHERE type = 'crate_link' AND requested_by = $1`, f.admin) != 3 {
		t.Fatal("crate jobs missing")
	}
	if f.count(`SELECT 1 FROM jobs b, jobs c WHERE b.type = 'build' AND c.type IN ('crate_create', 'crate_link') AND b.id < c.id`) != 0 {
		t.Fatal("a build was queued before the crate jobs")
	}
	for _, a := range []string{"config.crate_create", "config.crate_link"} {
		if f.count(`SELECT 1 FROM audit_log WHERE action = $1`, a) == 0 {
			t.Fatalf("no %s audit", a)
		}
	}
	// A second job does nothing more.
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT 1 FROM buckets`) != 2 || f.count(`SELECT 1 FROM bucket_links`) != 3 || f.count(`SELECT 1 FROM jobs WHERE type = 'crate_link'`) != 3 {
		t.Fatalf("applied twice: %s", f.snapshot())
	}
}

func TestMemberPushWithCratesWaitsUntilApproved(t *testing.T) {
	f := newFix(t)
	f.connect()
	// The plan is recorded for the approver to see; nothing is written until the job runs.
	req, hash := f.pushRequest(pushOpts{yaml: cratesYAML})
	if f.count(`SELECT 1 FROM buckets`) != 0 || f.count(`SELECT 1 FROM bucket_links`) != 0 {
		t.Fatal("something was written before approval")
	}
	var plan string
	if err := f.pool.QueryRow(context.Background(), `SELECT plan::text FROM change_requests WHERE id = $1`, req).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"crate_create"`, `"crate_link"`, `"crate": "uploads"`, `"quotaMb": 2048`} {
		if !strings.Contains(plan, want) {
			t.Fatalf("plan lacks %s: %s", want, plan)
		}
	}
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("%q %q", st, e)
	}
	// The approving admin is the creator, as for a direct push.
	if f.count(`SELECT 1 FROM buckets WHERE created_by = $1 AND created_via = 'modulo_yml'`, f.admin) != 2 {
		t.Fatal("crates are not in the approver's name")
	}
}

func TestStaleCratePlanReturnsToPending(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: cratesYAML})
	// Somebody makes a crate with the same name in the panel while the request waits.
	f.exec(`INSERT INTO buckets (project_id, slug, quota_mb, created_by) VALUES ($1, 'uploads', 500, $2)`, f.proj, f.admin)
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "pending" {
		t.Fatalf("status %q", st)
	}
	if f.count(`SELECT 1 FROM buckets`) != 1 || f.count(`SELECT 1 FROM bucket_links`) != 0 {
		t.Fatal("a stale plan was applied")
	}
}

func TestRemovingCratesKeepsDataAndLinks(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: cratesYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	// The crates become ready as the agent would leave them (the jobs ran).
	f.exec(`UPDATE buckets SET status = 'ready', sealed_browse_secret = '\x01', key_id = 'k', garage_key_id = 'GK0'`)
	f.exec(`UPDATE bucket_links SET status = 'ready', sealed_secret = '\x01', key_id = 'k', garage_key_id = 'GK1'`)
	before := f.count(`SELECT 1 FROM jobs`)

	// 1. The app stops listing one crate: its link stays.
	const dropOne = `
version: 2
apps:
  web:
    port: 3000
    crates: [uploads]
  worker:
    crates: [exports]
crates:
  uploads: {}
  exports:
    quota_mb: 2048
    env_prefix: EXPORTS_S3_
`
	req2, hash2 := f.pushRequest(pushOpts{commit: pushSha2, yaml: dropOne, direct: true})
	if err := f.applyReq(req2, hash2); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req2); st != "applied" {
		t.Fatalf("%q %q", st, e)
	}
	if f.count(`SELECT 1 FROM bucket_links WHERE status = 'ready'`) != 3 || f.count(`SELECT 1 FROM buckets WHERE status = 'ready'`) != 2 {
		t.Fatalf("a link or crate changed: %s", f.snapshot())
	}
	// The omission is only a note: no release item, so no audit row for it.
	if f.count(`SELECT 1 FROM audit_log WHERE action = 'config.crate_link_release'`) != 0 {
		t.Fatal("a release was recorded")
	}
	// No crate job beyond what the first push queued.
	if f.count(`SELECT 1 FROM jobs WHERE type LIKE 'crate_%'`) != 5 || f.count(`SELECT 1 FROM jobs`) <= before {
		t.Fatalf("unexpected crate jobs: %d", f.count(`SELECT 1 FROM jobs WHERE type LIKE 'crate_%'`))
	}

	// 2. The file stops speaking about crates at all: the field is released, nothing is deleted.
	const noCrates = `
version: 2
apps:
  web:
    port: 3000
  worker:
    memory: 256
`
	req3, hash3 := f.pushRequest(pushOpts{commit: "cccccccccccccccccccccccccccccccccccccccc", yaml: noCrates, direct: true})
	if err := f.applyReq(req3, hash3); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req3); st != "applied" {
		t.Fatalf("%q %q", st, e)
	}
	if f.count(`SELECT 1 FROM bucket_links WHERE status = 'ready'`) != 3 || f.count(`SELECT 1 FROM buckets WHERE status = 'ready'`) != 2 {
		t.Fatalf("data or links lost: %s", f.snapshot())
	}
	if m := f.appField("web", "managed_fields"); m != "{port}" {
		t.Fatalf("web managed %s", m)
	}
	if f.count(`SELECT 1 FROM jobs WHERE type IN ('crate_unlink', 'crate_delete')`) != 0 {
		t.Fatal("something was unlinked or deleted")
	}
}

func TestFileNeverChangesAnExistingCrate(t *testing.T) {
	f := newFix(t)
	f.connect()
	f.exec(`INSERT INTO buckets (project_id, slug, quota_mb, created_by) VALUES ($1, 'exports', 300, $2)`, f.proj, f.admin)
	req, hash := f.pushRequest(pushOpts{yaml: cratesYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" {
		t.Fatalf("%q %q", st, e)
	}
	// The panel's 300 MB stays although the file says 2048; the plan said so in a note.
	if _, via, quota, _ := f.crateRow("exports"); quota != "300" || via != "panel" {
		t.Fatalf("exports: %s %s", via, quota)
	}
	var plan string
	if err := f.pool.QueryRow(context.Background(), `SELECT plan::text FROM change_requests WHERE id = $1`, req).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, "the panel's value stays") {
		t.Fatalf("no note: %s", plan)
	}
	// Only the new crate got a create job; the old crate still gets links.
	if f.count(`SELECT 1 FROM jobs WHERE type = 'crate_create'`) != 1 || f.count(`SELECT 1 FROM bucket_links`) != 3 {
		t.Fatalf("jobs: %s", f.snapshot())
	}
}

func TestCrateCapsHold(t *testing.T) {
	t.Run("five crates a project", func(t *testing.T) {
		f := newFix(t)
		f.connect()
		for i := 0; i < 5; i++ {
			f.exec(`INSERT INTO buckets (project_id, slug, quota_mb) VALUES ($1, $2, 100)`, f.proj, fmt.Sprintf("x%d", i))
		}
		req, hash := f.pushRequest(pushOpts{yaml: cratesYAML, direct: true})
		if err := f.applyReq(req, hash); err != nil {
			t.Fatal(err)
		}
		if st, e := f.status(req); st != "failed" || !strings.Contains(e, "limit") {
			t.Fatalf("%q %q", st, e)
		}
		if f.count(`SELECT 1 FROM buckets`) != 5 || f.count(`SELECT 1 FROM apps`) != 0 {
			t.Fatal("a half apply was kept")
		}
	})
	t.Run("three at once", func(t *testing.T) {
		f := newFix(t)
		f.connect()
		const y = "version: 2\ncrates:\n  a:\n  b:\n  c:\n"
		req, hash := f.pushRequest(pushOpts{yaml: y, direct: true})
		if err := f.applyReq(req, hash); err != nil {
			t.Fatal(err)
		}
		if st, e := f.status(req); st != "failed" || !strings.Contains(e, "3 new crates at once") {
			t.Fatalf("%q %q", st, e)
		}
	})
	t.Run("per day", func(t *testing.T) {
		f := newFix(t)
		f.connect()
		for i := 0; i < 4; i++ {
			f.exec(`INSERT INTO buckets (project_id, slug, quota_mb, created_via) VALUES ($1, $2, 100, 'modulo_yml')`, f.proj, fmt.Sprintf("d%d", i))
		}
		f.exec(`DELETE FROM buckets WHERE slug = 'd0'`) // four in 24 hours is still four created... three rows left
		f.exec(`INSERT INTO buckets (project_id, slug, quota_mb, created_via) VALUES ($1, 'd0', 100, 'modulo_yml')`, f.proj)
		req, hash := f.pushRequest(pushOpts{yaml: "version: 2\ncrates:\n  fresh:\n", direct: true})
		if err := f.applyReq(req, hash); err != nil {
			t.Fatal(err)
		}
		if st, e := f.status(req); st != "failed" || !strings.Contains(e, "24 hours") {
			t.Fatalf("%q %q", st, e)
		}
	})
	t.Run("budget", func(t *testing.T) {
		f := newFix(t)
		f.connect()
		f.exec(`INSERT INTO buckets (project_id, slug, quota_mb) VALUES ($1, 'big1', 10240), ($1, 'big2', 10240)`, f.proj)
		req, hash := f.pushRequest(pushOpts{yaml: "version: 2\ncrates:\n  more: {quota_mb: 10240}\n", direct: true})
		if err := f.applyReq(req, hash); err != nil {
			t.Fatal(err)
		}
		if st, e := f.status(req); st != "failed" || !strings.Contains(e, "budget") {
			t.Fatalf("%q %q", st, e)
		}
	})
	t.Run("cap hit after planning is refused by the trigger", func(t *testing.T) {
		f := newFix(t)
		f.connect()
		req, hash := f.pushRequest(pushOpts{yaml: cratesYAML, direct: true})
		f.svc.afterStage = func(s string) error {
			if s == "planned" {
				for i := 0; i < 4; i++ {
					f.exec(`INSERT INTO buckets (project_id, slug, quota_mb) VALUES ($1, $2, 100)`, f.proj, fmt.Sprintf("r%d", i))
				}
			}
			return nil
		}
		if err := f.applyReq(req, hash); err != nil {
			t.Fatal(err)
		}
		if st, e := f.status(req); st != "failed" || !strings.Contains(e, "crate limit") {
			t.Fatalf("%q %q", st, e)
		}
		if f.count(`SELECT 1 FROM buckets`) != 4 || f.count(`SELECT 1 FROM apps`) != 0 {
			t.Fatal("a half apply was kept")
		}
	})
	t.Run("link prefix taken by an env var", func(t *testing.T) {
		f := newFix(t)
		f.connect()
		f.exec(`INSERT INTO env_vars (project_id, key, sealed_value, key_id) VALUES ($1, 'S3_BUCKET', '\x01', 'k')`, f.proj)
		req, hash := f.pushRequest(pushOpts{yaml: cratesYAML, direct: true})
		if err := f.applyReq(req, hash); err != nil {
			t.Fatal(err)
		}
		if st, e := f.status(req); st != "failed" || !strings.Contains(e, "S3_BUCKET") {
			t.Fatalf("%q %q", st, e)
		}
	})
}

// A member's push that only leaves a linked crate out plans a note and a deploy, no
// crate item, so applying it changes no link and writes no release audit.
func TestMemberPushOmittingLinkedCrateHasNoCrateItem(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: cratesYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE buckets SET status = 'ready', sealed_browse_secret = '\x01', key_id = 'k', garage_key_id = 'GK0'`)
	f.exec(`UPDATE bucket_links SET status = 'ready', sealed_secret = '\x01', key_id = 'k', garage_key_id = 'GK1'`)
	const dropOne = `
version: 2
apps:
  web:
    port: 3000
    crates: [uploads]
  worker:
    crates: [exports]
crates:
  uploads: {}
  exports:
    quota_mb: 2048
    env_prefix: EXPORTS_S3_
`
	req2, hash2 := f.pushRequest(pushOpts{commit: pushSha2, yaml: dropOne})
	var plan string
	if err := f.pool.QueryRow(context.Background(), `SELECT plan::text FROM change_requests WHERE id = $1`, req2).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"crate_link_release", `"crate_link"`, `"crate_create"`} {
		if strings.Contains(plan, bad) {
			t.Fatalf("plan has %s: %s", bad, plan)
		}
	}
	if err := f.applyReq(req2, hash2); err != nil {
		t.Fatal(err)
	}
	if f.count(`SELECT 1 FROM bucket_links WHERE status = 'ready'`) != 3 {
		t.Fatalf("a link changed: %s", f.snapshot())
	}
	if f.count(`SELECT 1 FROM audit_log WHERE action = 'config.crate_link_release'`) != 0 {
		t.Fatal("a release was recorded")
	}
}
