//go:build integration

package changeapply

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	sha1 = "0123456789abcdef0123456789abcdef01234567"
	sha2 = "89abcdef0123456789abcdef0123456789abcdef"
)

type fix struct {
	t     *testing.T
	pool  *pgxpool.Pool
	svc   *Service
	proj  uuid.UUID
	admin uuid.UUID // project admin: has deploy.approve
	dev   uuid.UUID // developer: has not
	app   uuid.UUID

	files  *fakeFiles
	source uuid.UUID
}

func newFix(t *testing.T) *fix {
	t.Helper()
	pool, _ := testdb.New(t)
	f := &fix{t: t, pool: pool}
	f.svc = New(deps.Deps{Pool: pool, Q: db.New(pool), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	f.proj = testdb.Project(t, pool, "p1")
	f.admin = testdb.User(t, pool, false)
	f.dev = testdb.User(t, pool, false)
	testdb.Member(t, pool, f.proj, f.admin, "admin")
	testdb.Member(t, pool, f.proj, f.dev, "developer")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	f.app = testdb.App(t, pool, f.proj, "site", 10, "main")
	return f
}

func (f *fix) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

func (f *fix) count(q string, args ...any) int { return testdb.Count(f.t, f.pool, q, args...) }

// deployment inserts a build and a deployment of the app. live makes it the app's current one.
func (f *fix) deployment(status string, live bool) (build, dep uuid.UUID) {
	f.t.Helper()
	ctx := context.Background()
	if err := f.pool.QueryRow(ctx, `INSERT INTO builds (app_id, commit_sha, trigger, status, image_ref) VALUES ($1, $2, 'push', 'succeeded', 'img:1') RETURNING id`, f.app, sha1).Scan(&build); err != nil {
		f.t.Fatal(err)
	}
	liveAt := "NULL"
	if live || status == "live" || status == "superseded" {
		liveAt = "now()"
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO deployments (app_id, build_id, trigger, status, image_ref, commit_sha, live_at) VALUES ($1, $2, 'push', $3, 'img:1', $4, `+liveAt+`) RETURNING id`, f.app, build, status, sha1).Scan(&dep); err != nil {
		f.t.Fatal(err)
	}
	if live {
		f.exec(`UPDATE apps SET current_deployment_id = $1 WHERE id = $2`, dep, f.app)
	}
	return build, dep
}

// request inserts an applying request of an app kind, decided by decider, with its true hash.
func (f *fix) request(kind string, decider uuid.UUID, commit string, source *uuid.UUID) (uuid.UUID, string) {
	f.t.Helper()
	src := ""
	if source != nil {
		src = source.String()
	}
	hash := RequestHash(kind, f.proj.String(), f.app.String(), commit, src)
	var sha any
	if commit != "" {
		sha = commit
	}
	var id uuid.UUID
	if err := f.pool.QueryRow(context.Background(), `
INSERT INTO change_requests (project_id, kind, status, app_id, commit_sha, source_deployment_id, requested_by, plan_hash, decided_by, decided_at)
VALUES ($1, $2, 'applying', $3, $4, $5, $6, $7, $8, now()) RETURNING id`,
		f.proj, kind, f.app, sha, source, f.dev, hash, decider).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id, hash
}

// job builds the job row the queue would hand the handler.
func (f *fix) job(req uuid.UUID, hash string, requester uuid.UUID) db.Job {
	payload, _ := json.Marshal(contracts.ChangeApplyPayload{RequestID: req.String(), PlanHash: hash})
	return db.Job{
		ID: 1, Type: string(contracts.JobChangeApply), Payload: payload,
		ProjectID:   uuid.NullUUID{UUID: f.proj, Valid: true},
		RequestedBy: uuid.NullUUID{UUID: requester, Valid: true},
	}
}

func (f *fix) status(req uuid.UUID) (status, errText string) {
	f.t.Helper()
	if err := f.pool.QueryRow(context.Background(), `SELECT status, coalesce(error, '') FROM change_requests WHERE id = $1`, req).Scan(&status, &errText); err != nil {
		f.t.Fatal(err)
	}
	return
}
