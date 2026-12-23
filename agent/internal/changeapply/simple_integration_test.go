//go:build integration

package changeapply

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
)

func TestBuildRequestIsApplied(t *testing.T) {
	f := newFix(t)
	req, hash := f.request("build", f.admin, sha1, nil)
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" || e != "" {
		t.Fatalf("status %q %q", st, e)
	}
	if n := f.count(`SELECT 1 FROM builds WHERE app_id = $1 AND change_request_id = $2 AND requested_by = $3 AND commit_sha = $4 AND trigger = 'manual'`, f.app, req, f.admin, sha1); n != 1 {
		t.Fatalf("builds = %d", n)
	}
	if n := f.count(`SELECT 1 FROM jobs WHERE type = 'build' AND requested_by = $1 AND project_id = $2`, f.admin, f.proj); n != 1 {
		t.Fatalf("build jobs = %d", n)
	}
	if n := f.count(`SELECT 1 FROM audit_log WHERE action = 'change.apply' AND actor_id = $1`, f.admin); n != 1 {
		t.Fatalf("audit = %d", n)
	}
}

func TestDoubleJobAppliesOnce(t *testing.T) {
	f := newFix(t)
	req, hash := f.request("build", f.admin, "", nil)
	for i := 0; i < 3; i++ { // a double click, a retry after the commit
		if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count(`SELECT 1 FROM builds WHERE change_request_id = $1`, req); n != 1 {
		t.Fatalf("builds = %d", n)
	}
	if n := f.count(`SELECT 1 FROM jobs WHERE type = 'build'`); n != 1 {
		t.Fatalf("jobs = %d", n)
	}
}

func TestRedeployAndRollback(t *testing.T) {
	f := newFix(t)
	_, cur := f.deployment("live", true)
	req, hash := f.request("redeploy", f.admin, sha1, &cur)
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "applied" {
		t.Fatalf("redeploy status %q", st)
	}
	if n := f.count(`SELECT 1 FROM deployments WHERE change_request_id = $1 AND trigger = 'redeploy' AND requested_by = $2 AND image_ref = 'img:1'`, req, f.admin); n != 1 {
		t.Fatal("no redeploy deployment")
	}
	if n := f.count(`SELECT 1 FROM jobs WHERE type = 'deploy' AND requested_by = $1`, f.admin); n != 1 {
		t.Fatal("no deploy job")
	}

	// A rollback to an earlier deployment that was live.
	_, old := f.deployment("superseded", false)
	req2, hash2 := f.request("rollback", f.admin, sha1, &old)
	if err := f.svc.Handle(context.Background(), f.job(req2, hash2, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req2); st != "applied" {
		t.Fatalf("rollback status %q", st)
	}
	if n := f.count(`SELECT 1 FROM deployments WHERE change_request_id = $1 AND trigger = 'rollback'`, req2); n != 1 {
		t.Fatal("no rollback deployment")
	}
}

func TestRequestsThatCannotRunFailWithAReason(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *fix) (kind string, src *uuid.UUID)
		want  string
	}{
		{"image gone (redeploy)", func(f *fix) (string, *uuid.UUID) {
			b, d := f.deployment("live", true)
			f.exec(`UPDATE builds SET image_pruned_at = now() WHERE id = $1`, b)
			return "redeploy", &d
		}, reasonImageGone},
		{"image gone (rollback)", func(f *fix) (string, *uuid.UUID) {
			b, d := f.deployment("superseded", false)
			f.exec(`UPDATE builds SET image_pruned_at = now() WHERE id = $1`, b)
			return "rollback", &d
		}, reasonImageGone},
		{"newer deployment went live", func(f *fix) (string, *uuid.UUID) {
			_, old := f.deployment("superseded", false)
			f.deployment("live", true)
			return "redeploy", &old
		}, reasonNewerDeployment},
		{"never live", func(f *fix) (string, *uuid.UUID) {
			_, d := f.deployment("failed", false)
			return "rollback", &d
		}, reasonNeverLive},
		{"app being deleted", func(f *fix) (string, *uuid.UUID) {
			f.exec(`UPDATE apps SET status = 'deleting' WHERE id = $1`, f.app)
			return "build", nil
		}, reasonAppDeleting},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFix(t)
			kind, src := tc.setup(f)
			req, hash := f.request(kind, f.admin, sha1, src)
			if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
				t.Fatal(err)
			}
			if st, e := f.status(req); st != "failed" || e != tc.want {
				t.Fatalf("status %q error %q", st, e)
			}
			if f.count(`SELECT 1 FROM jobs WHERE type IN ('build', 'deploy')`) != 0 {
				t.Fatal("a job was queued for a failed request")
			}
			if f.count(`SELECT 1 FROM audit_log WHERE action = 'change.failed'`) != 1 {
				t.Fatal("failure not audited")
			}
		})
	}
}

func TestSourceDeploymentDeletedMeanwhileFailsTheRequest(t *testing.T) {
	f := newFix(t)
	_, d := f.deployment("superseded", false)
	req, _ := f.request("rollback", f.admin, sha1, &d)
	// The trigger in migration 17 fails a waiting request when its deployment goes.
	f.exec(`DELETE FROM deployments WHERE id = $1`, d)
	if st, _ := f.status(req); st != "failed" {
		t.Fatalf("status %q", st)
	}
}

func TestRoleLostBetweenApprovalAndApply(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"demoted", `UPDATE memberships SET role = 'developer' WHERE user_id = $1`},
		{"removed", `DELETE FROM memberships WHERE user_id = $1`},
		{"blocked", `INSERT INTO access_rules (kind, match_type, value) SELECT 'block', 'github_login', lower(login) FROM users WHERE id = $1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFix(t)
			req, hash := f.request("build", f.admin, sha1, nil)
			f.exec(tc.sql, f.admin)
			if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
				t.Fatal(err)
			}
			if st, e := f.status(req); st != "failed" || e != reasonApproverGone {
				t.Fatalf("status %q %q", st, e)
			}
			if f.count(`SELECT 1 FROM builds`) != 0 || f.count(`SELECT 1 FROM jobs WHERE type = 'build'`) != 0 {
				t.Fatal("something was queued")
			}
		})
	}
}

func TestJobRequesterOtherThanDeciderIsRefused(t *testing.T) {
	f := newFix(t)
	other := testdb.User(t, f.pool, false)
	testdb.Member(t, f.pool, f.proj, other, "owner") // a real approver, but not the one who decided
	req, hash := f.request("build", f.admin, sha1, nil)
	err := f.svc.Handle(context.Background(), f.job(req, hash, other))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v, want a permanent refusal", err)
	}
	if st, _ := f.status(req); st != "applying" {
		t.Fatalf("a stray job changed the request: %q", st)
	}
	if f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("a build was queued")
	}
	// A job from another project is refused too.
	j := f.job(req, hash, f.admin)
	j.ProjectID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
	if err := f.svc.Handle(context.Background(), j); err == nil || !queue.IsPermanent(err) {
		t.Fatalf("other project: err = %v", err)
	}
}

func TestStaleOrTamperedHashFails(t *testing.T) {
	f := newFix(t)
	req, hash := f.request("build", f.admin, sha1, nil)
	// The job carries a hash other than the stored one.
	other := RequestHash("build", f.proj.String(), f.app.String(), sha2, "")
	if err := f.svc.Handle(context.Background(), f.job(req, other, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "failed" || e != reasonRequestChanged {
		t.Fatalf("payload hash: %q %q", st, e)
	}
	// The row's own columns no longer match its stored hash.
	req2, hash2 := f.request("build", f.admin, sha1, nil)
	f.exec(`UPDATE change_requests SET commit_sha = $1 WHERE id = $2`, sha2, req2)
	if err := f.svc.Handle(context.Background(), f.job(req2, hash2, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req2); st != "failed" || e != reasonRequestChanged {
		t.Fatalf("row hash: %q %q", st, e)
	}
	_ = hash
	if f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("a build was queued")
	}
}

func TestRequestAlreadyDecidedIsLeftAlone(t *testing.T) {
	for _, st := range []string{"pending", "rejected", "failed", "superseded"} {
		f := newFix(t)
		req, hash := f.request("build", f.admin, sha1, nil)
		switch st {
		case "pending":
			f.exec(`UPDATE change_requests SET status = 'pending', decided_by = NULL, decided_at = NULL WHERE id = $1`, req)
		default:
			f.exec(`UPDATE change_requests SET status = $2 WHERE id = $1`, req, st)
		}
		if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
			t.Fatal(err)
		}
		if got, _ := f.status(req); got != st {
			t.Fatalf("%s became %s", st, got)
		}
		if f.count(`SELECT 1 FROM builds`) != 0 {
			t.Fatalf("%s: a build was queued", st)
		}
	}
}

func TestCrashBeforeCommitLeavesNothingAndRetryApplies(t *testing.T) {
	f := newFix(t)
	req, hash := f.request("build", f.admin, sha1, nil)
	// A context cancelled mid-way stands for a crash: the transaction rolls back.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.svc.Handle(ctx, f.job(req, hash, f.admin)); err == nil {
		t.Fatal("expected an error")
	}
	if st, _ := f.status(req); st != "applying" || f.count(`SELECT 1 FROM builds`) != 0 || f.count(`SELECT 1 FROM jobs WHERE type = 'build'`) != 0 {
		t.Fatalf("a crash left %q with rows", st)
	}
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "applied" || f.count(`SELECT 1 FROM builds`) != 1 {
		t.Fatalf("retry: %q", st)
	}
}

func TestNothingOfAnotherProjectIsReachable(t *testing.T) {
	f := newFix(t)
	// An app of another project: a request cannot even be stored against it
	// (composite key), and a job aimed at it by hand does nothing.
	other := testdb.Project(t, f.pool, "p2")
	testdb.Installation(t, f.pool, 2, 20, "acme/other")
	otherApp := testdb.App(t, f.pool, other, "other", 20, "main")
	_, err := f.pool.Exec(context.Background(), `
INSERT INTO change_requests (project_id, kind, status, app_id, plan_hash, decided_by, decided_at)
VALUES ($1, 'build', 'applying', $2, $3, $4, now())`, f.proj, otherApp, RequestHash("build", "", "", "", ""), f.admin)
	if err == nil {
		t.Fatal("a request for another project's app was stored")
	}
	// The admin of p1 has no role in p2: a request there decided by them fails.
	var id uuid.UUID
	hash := RequestHash("build", other.String(), otherApp.String(), "", "")
	if err := f.pool.QueryRow(context.Background(), `
INSERT INTO change_requests (project_id, kind, status, app_id, plan_hash, decided_by, decided_at)
VALUES ($1, 'build', 'applying', $2, $3, $4, now()) RETURNING id`, other, otherApp, hash, f.admin).Scan(&id); err != nil {
		t.Fatal(err)
	}
	j := f.job(id, hash, f.admin)
	j.ProjectID = uuid.NullUUID{UUID: other, Valid: true}
	if err := f.svc.Handle(context.Background(), j); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(id); st != "failed" || e != reasonApproverGone {
		t.Fatalf("%q %q", st, e)
	}
	if f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatal("a build was queued in another project")
	}
}

func TestQueueNetFailsOnlyWhenNoOtherJobIsLive(t *testing.T) {
	f := newFix(t)
	req, hash := f.request("build", f.admin, sha1, nil)
	payload := `{"request_id":"` + req.String() + `","plan_hash":"` + hash + `"}`
	real := testdb.Job(t, f.pool, "change_apply", payload, &f.proj, &f.admin)
	stray := testdb.Job(t, f.pool, "change_apply", payload, &f.proj, &f.dev)
	// The stray job fails: the real one is still queued, so the request stays.
	n, err := f.svc.q.FailChangeRequestForJob(context.Background(), db.FailChangeRequestForJobParams{ID: req, JobID: stray, Error: "x"})
	if err != nil || n != 0 {
		t.Fatalf("stray failure killed the request: n=%d err=%v", n, err)
	}
	f.exec(`UPDATE jobs SET status = 'failed' WHERE id = $1`, stray)
	// The real job fails and no other is live: the request fails with it.
	f.exec(`UPDATE jobs SET status = 'failed' WHERE id = $1`, real)
	n, err = f.svc.q.FailChangeRequestForJob(context.Background(), db.FailChangeRequestForJobParams{ID: req, JobID: real, Error: "gave up"})
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if st, _ := f.status(req); st != "failed" {
		t.Fatal(st)
	}
}
