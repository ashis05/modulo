//go:build integration

package changeapply

import (
	"context"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/google/uuid"
)

// An approved release_rollback or release_restore request becomes a
// queued release_runs row and a job in the approver's name.

// releaseFix adds a rollback command, a live deployment, a linked database and a
// ready snapshot to the base fixture.
type releaseFix struct {
	*fix
	database uuid.UUID
	snapshot uuid.UUID
}

func newReleaseFix(t *testing.T) *releaseFix {
	f := &releaseFix{fix: newFix(t)}
	f.exec(`UPDATE apps SET rollback_command = 'npx knex migrate:down' WHERE id = $1`, f.app)
	f.deployment("live", true)
	if err := f.pool.QueryRow(context.Background(), `
INSERT INTO databases (project_id, slug, kind, version, status, memory_mb, cpu_millis, disk_quota_mb, created_via, image_ref,
                       sealed_password, sealed_ro_password, sealed_rw_password, key_id)
VALUES ($1, 'main-pg', 'postgres', '18', 'ready', 512, 1000, 2048, 'panel', 'postgres:18@sha256:x', '\x00', '\x00', '\x00', 'k') RETURNING id`, f.proj).Scan(&f.database); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, 'DATABASE_URL')`, f.database, f.app, f.proj)
	f.snapshot = f.newSnapshot(f.app, f.database)
	return f
}

func (f *releaseFix) newSnapshot(app, database uuid.UUID) uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	name := uuid.NewString() + ".dump.age"
	if err := f.pool.QueryRow(context.Background(), `
INSERT INTO release_snapshots (database_id, app_id, project_id, kind, status, bytes, plain_bytes, sha256, key_id, pg_major, file_name)
VALUES ($1, $2, $3, 'pre_release', 'ready', 10, 10, repeat('a', 64), repeat('b', 12), 18, $4) RETURNING id`,
		database, app, f.proj, name).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// releaseRequest inserts an applying request with its true hash.
func (f *releaseFix) releaseRequest(kind string, decider uuid.UUID, snapshot *uuid.UUID) (uuid.UUID, string) {
	f.t.Helper()
	snap := ""
	if snapshot != nil {
		snap = snapshot.String()
	}
	hash := ReleaseRequestHash(kind, f.proj.String(), f.app.String(), snap)
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `
INSERT INTO change_requests (project_id, kind, status, app_id, release_snapshot_id, requested_by, plan_hash, decided_by, decided_at)
VALUES ($1, $2, 'applying', $3, $4, $5, $6, $7, now()) RETURNING id`,
		f.proj, kind, f.app, snapshot, f.dev, hash, decider).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id, hash
}

func TestApprovedRollbackQueuesTheJobAsTheApprover(t *testing.T) {
	f := newReleaseFix(t)
	req, hash := f.releaseRequest("release_rollback", f.admin, nil)
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" || e != "" {
		t.Fatalf("status %q %q", st, e)
	}
	// The run: queued, the app's command as of now, the approver as requester, the request linked.
	if n := f.count(`SELECT 1 FROM release_runs WHERE app_id = $1 AND kind = 'rollback_command' AND status = 'queued'
		AND command = 'npx knex migrate:down' AND requested_by = $2 AND change_request_id = $3 AND snapshot_id IS NULL`, f.app, f.admin, req); n != 1 {
		t.Fatalf("runs = %d", n)
	}
	// The job: in the approver's name, not the member's.
	if n := f.count(`SELECT 1 FROM jobs j JOIN release_runs r ON j.payload->>'run_id' = r.id::text
		WHERE j.type = 'release_rollback' AND j.requested_by = $1 AND j.project_id = $2 AND r.change_request_id = $3`, f.admin, f.proj, req); n != 1 {
		t.Fatal("no release_rollback job for the approver")
	}
	if n := f.count(`SELECT 1 FROM jobs WHERE requested_by = $1`, f.dev); n != 0 {
		t.Fatal("a job carries the member as requester")
	}
	if n := f.count(`SELECT 1 FROM audit_log WHERE action = 'change.apply' AND actor_id = $1 AND metadata->>'kind' = 'release_rollback'`, f.admin); n != 1 {
		t.Fatalf("audit = %d", n)
	}
	// A replay applies nothing twice.
	for i := 0; i < 2; i++ {
		if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
			t.Fatal(err)
		}
	}
	if n := f.count(`SELECT 1 FROM release_runs WHERE change_request_id = $1`, req); n != 1 {
		t.Fatalf("runs after replay = %d", n)
	}
	if n := f.count(`SELECT 1 FROM jobs WHERE type = 'release_rollback'`); n != 1 {
		t.Fatalf("jobs after replay = %d", n)
	}
}

func TestApprovedRestoreNamesItsSnapshot(t *testing.T) {
	f := newReleaseFix(t)
	req, hash := f.releaseRequest("release_restore", f.admin, &f.snapshot)
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, e := f.status(req); st != "applied" || e != "" {
		t.Fatalf("status %q %q", st, e)
	}
	if n := f.count(`SELECT 1 FROM release_runs WHERE app_id = $1 AND kind = 'restore' AND status = 'queued'
		AND command IS NULL AND snapshot_id = $2 AND requested_by = $3 AND change_request_id = $4`, f.app, f.snapshot, f.admin, req); n != 1 {
		t.Fatal("no queued restore run")
	}
	if n := f.count(`SELECT 1 FROM jobs WHERE type = 'release_restore' AND requested_by = $1`, f.admin); n != 1 {
		t.Fatal("no release_restore job for the approver")
	}
}

func TestReleaseRequestsThatCannotRunFailWithAReason(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *releaseFix) (kind string, snap *uuid.UUID, decider uuid.UUID)
		want  string
	}{
		{"approver is only a developer", func(f *releaseFix) (string, *uuid.UUID, uuid.UUID) { return "release_rollback", nil, f.dev }, "no longer has permission"},
		{"rollback command removed since", func(f *releaseFix) (string, *uuid.UUID, uuid.UUID) {
			f.exec(`UPDATE apps SET rollback_command = NULL WHERE id = $1`, f.app)
			return "release_rollback", nil, f.admin
		}, "no rollback command"},
		{"no live deployment", func(f *releaseFix) (string, *uuid.UUID, uuid.UUID) {
			f.exec(`UPDATE apps SET current_deployment_id = NULL WHERE id = $1`, f.app)
			return "release_rollback", nil, f.admin
		}, "no live deployment"},
		{"snapshot pruned since", func(f *releaseFix) (string, *uuid.UUID, uuid.UUID) {
			f.exec(`UPDATE release_snapshots SET status = 'pruned', pruned_at = now() WHERE id = $1`, f.snapshot)
			return "release_restore", &f.snapshot, f.admin
		}, "no longer exists"},
		{"another action is running", func(f *releaseFix) (string, *uuid.UUID, uuid.UUID) {
			f.exec(`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by) VALUES ($1, $2, 'rollback_command', 'running', 'x', $3)`, f.app, f.proj, f.admin)
			return "release_rollback", nil, f.admin
		}, "already running"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newReleaseFix(t)
			kind, snap, decider := tc.setup(f)
			req, hash := f.releaseRequest(kind, decider, snap)
			if err := f.svc.Handle(context.Background(), f.job(req, hash, decider)); err != nil {
				t.Fatal(err)
			}
			st, e := f.status(req)
			if st != "failed" || !strings.Contains(e, tc.want) {
				t.Fatalf("status %q %q, want failed containing %q", st, e, tc.want)
			}
			if n := f.count(`SELECT 1 FROM jobs WHERE type IN ('release_rollback', 'release_restore')`); n != 0 {
				t.Fatalf("a job was queued: %d", n)
			}
		})
	}
}

// The database already refuses a request that names another app's snapshot (a
// composite foreign key), so change_apply never meets one.
func TestRequestForAnotherAppsSnapshotCannotBeFiled(t *testing.T) {
	f := newReleaseFix(t)
	s := f.newSnapshot(f.otherApp(), f.database)
	_, err := f.pool.Exec(context.Background(), `
INSERT INTO change_requests (project_id, kind, status, app_id, release_snapshot_id, requested_by, plan_hash)
VALUES ($1, 'release_restore', 'pending', $2, $3, $4, repeat('a', 64))`, f.proj, f.app, s, f.dev)
	if err == nil {
		t.Fatal("a request for another app's snapshot was accepted")
	}
}

func (f *releaseFix) otherApp() uuid.UUID {
	f.t.Helper()
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO apps (project_id, slug, name, repo_id, production_branch) VALUES ($1, 'other', 'other', 10, 'main') RETURNING id`, f.proj).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	f.exec(`INSERT INTO database_links (database_id, app_id, project_id, env_key) VALUES ($1, $2, $3, 'DATABASE_URL')`, f.database, id, f.proj)
	return id
}

func TestReleaseRequestWithAWrongHashIsRefused(t *testing.T) {
	f := newReleaseFix(t)
	req, _ := f.releaseRequest("release_restore", f.admin, &f.snapshot)
	f.exec(`UPDATE change_requests SET plan_hash = repeat('0', 64) WHERE id = $1`, req)
	if err := f.svc.Handle(context.Background(), f.job(req, strings.Repeat("0", 64), f.admin)); err != nil {
		t.Fatal(err)
	}
	if st, _ := f.status(req); st != "failed" {
		t.Fatalf("status %q", st)
	}
}

func TestReleaseRequestForAnotherRequesterIsPermanent(t *testing.T) {
	f := newReleaseFix(t)
	req, hash := f.releaseRequest("release_rollback", f.admin, nil)
	if err := f.svc.Handle(context.Background(), f.job(req, hash, f.dev)); !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
}
