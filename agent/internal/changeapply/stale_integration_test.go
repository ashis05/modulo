//go:build integration

package changeapply

import (
	"context"
	"fmt"
	"testing"

	"github.com/ashis05/modulo/agent/internal/queue"
)

// A build asked for earlier must not go live over a deployment that went live
// after the request was made.
func TestBuildRefusedAfterANewerDeploymentWentLive(t *testing.T) {
	f := newFix(t)
	f.deployment("live", true) // before the request: fine
	req, hash := f.request("build", f.admin, sha1, nil)
	f.deployment("superseded", false) // went live after the request was created (live_at is set), then was replaced
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "failed" || e != reasonBuildStale {
		t.Fatalf("status %q %q", st, e)
	}
	if f.count(`SELECT 1 FROM builds WHERE change_request_id = $1`, req) != 0 || f.count(`SELECT 1 FROM jobs WHERE type = 'build'`) != 0 {
		t.Fatal("a refused build was queued")
	}
}

func TestBuildAllowedWhenTheLiveDeploymentIsOlderThanTheRequest(t *testing.T) {
	f := newFix(t)
	f.deployment("live", true)
	req, hash := f.request("build", f.admin, sha1, nil)
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" || e != "" {
		t.Fatalf("status %q %q", st, e)
	}
}

// A redeploy of a deployment that is no longer the live one is refused, a rollback
// to an earlier one stays allowed.
func TestRedeployRefusedAndRollbackAllowedAfterANewerDeployment(t *testing.T) {
	f := newFix(t)
	_, old := f.deployment("superseded", false)
	redeploy, h1 := f.request("redeploy", f.admin, sha1, &old)
	rollback, h2 := f.request("rollback", f.admin, sha1, &old)
	f.deployment("live", true) // newer, live after both requests
	if err := f.svc.Handle(context.Background(), f.job(redeploy, h1, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(redeploy); st != "failed" || e != reasonNewerDeployment {
		t.Fatalf("redeploy %q %q", st, e)
	}
	if err := f.svc.Handle(context.Background(), f.job(rollback, h2, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(rollback); st != "applied" || e != "" {
		t.Fatalf("rollback %q %q", st, e)
	}
}

func TestPushRequestOfABranchThatMovedFailsWithAFixedReason(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	f.files.mu.Lock()
	f.files.err = fmt.Errorf("fetch: %w", ErrBranchMoved)
	f.files.mu.Unlock()
	if err := f.applyReq(req, hash); err != nil {
		t.Fatalf("a moved branch must end the request, not retry: %v", err)
	}
	if st, e := f.status(req); st != "failed" || e != reasonBranchMoved {
		t.Fatalf("status %q %q", st, e)
	}
	if f.count(`SELECT 1 FROM apps`) != 0 || f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatalf("a refused push wrote rows: %s", f.snapshot())
	}
}

// A job that arrives after the request was applied does not read the file (no clone).
func TestDuplicateJobAfterAppliedDoesNotClone(t *testing.T) {
	f := newFix(t)
	f.connect()
	req, hash := f.pushRequest(pushOpts{yaml: baseYAML, direct: true})
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "applied" {
		t.Fatalf("status %q", st)
	}
	f.files.mu.Lock()
	f.files.reads = 0
	f.files.mu.Unlock()
	if err := f.applyReq(req, hash); err != nil {
		t.Fatal(err)
	}
	f.files.mu.Lock()
	reads := f.files.reads
	f.files.mu.Unlock()
	if reads != 0 {
		t.Fatalf("a duplicate job read the file %d times", reads)
	}
}

func TestChangeApplyWithoutARequesterIsRefused(t *testing.T) {
	f := newFix(t)
	req, hash := f.request("build", f.admin, sha1, nil)
	job := f.job(req, hash, f.admin)
	job.RequestedBy.Valid = false
	err := f.svc.Handle(context.Background(), job)
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("err = %v, want a permanent error", err)
	}
	if st, _ := f.status(req); st != "applying" || f.count(`SELECT 1 FROM builds`) != 0 {
		t.Fatalf("a job without a requester changed things (%q)", st)
	}
}
