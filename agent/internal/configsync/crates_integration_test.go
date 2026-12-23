//go:build integration

package configsync_test

import (
	"strings"
	"testing"
	"time"
)

// A modulo.yml with crates takes the same approval path as one with databases.

const cratesV2 = "version: 2\napps:\n  shop:\n    port: 9000\n    crates: [uploads]\ncrates:\n  uploads:\n    quota_mb: 1024\n"

func TestAdminPushWithCratesAppliesDirectly(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = cratesV2
	if err := e.run(sha1, e.delivery(sha1, 5001, e.adminL, time.Now())); err != nil {
		t.Fatal(err)
	}
	r := e.request(sha1)
	if r == nil || r.Status != "applying" || r.DecidedBy == nil || *r.DecidedBy != e.admin || !r.Decided ||
		r.Types != "crate_create,app_create,crate_link,app_deploy" {
		t.Fatalf("request %+v", r)
	}
	if e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply' AND requested_by = $1`, e.admin) != 1 {
		t.Fatal("no change_apply job")
	}
	// The sync only plans: nothing is created until change_apply runs.
	if e.count(`SELECT 1 FROM buckets`) != 0 || e.count(`SELECT 1 FROM jobs WHERE type LIKE 'crate_%'`) != 0 {
		t.Fatal("the sync created a crate")
	}
}

func TestMemberPushWithCratesWaits(t *testing.T) {
	e := newEnv(t)
	e.files["modulo.yml"] = cratesV2
	if err := e.run(sha1, e.delivery(sha1, 9999, "stranger", time.Now())); err != nil {
		t.Fatal(err)
	}
	r := e.request(sha1)
	if r == nil || r.Status != "pending" || r.DecidedBy != nil || r.Decided || r.By != nil ||
		r.Types != "crate_create,app_create,crate_link,app_deploy" {
		t.Fatalf("request %+v", r)
	}
	if e.count(`SELECT 1 FROM jobs WHERE type = 'change_apply'`) != 0 || e.count(`SELECT 1 FROM buckets`) != 0 ||
		e.count(`SELECT 1 FROM apps`) != 0 || e.count(`SELECT 1 FROM bucket_links`) != 0 {
		t.Fatal("a member's push with crates must not apply")
	}
	// The plan carries names and numbers only.
	var plan string
	if err := e.pool.QueryRow(t.Context(), `SELECT plan::text FROM change_requests WHERE commit_sha = $1`, sha1).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, `"quotaMb": 1024`) && !strings.Contains(plan, `"quotaMb":1024`) {
		t.Fatalf("plan %s", plan)
	}
}

func TestInvalidCratesFileBuildsNothing(t *testing.T) {
	e := newEnv(t)
	for _, y := range []string{
		"version: 2\napps:\n  shop:\n    crates: [nope]\n",
		"version: 2\ncrates:\n  a: {env_prefix: bad}\n",
		"version: 2\ncrates:\n  a: {quota_mb: 5}\n",
	} {
		e.files["modulo.yml"] = y
		sha := sha1
		if err := e.run(sha, e.delivery(sha, 5001, e.adminL, time.Now())); err != nil {
			t.Fatal(err)
		}
		if s := e.source(); s.Status != "invalid" {
			t.Fatalf("%q: source %+v", y, s)
		}
		if e.request(sha) != nil || e.count(`SELECT 1 FROM jobs`) != 0 || e.count(`SELECT 1 FROM buckets`) != 0 {
			t.Fatal("an invalid file queued work")
		}
	}
}
