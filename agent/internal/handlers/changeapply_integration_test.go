//go:build integration

package handlers

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

type noAccessGitHub struct{ github.API }

func (noAccessGitHub) InstallationToken(context.Context, int64, string) (github.Token, error) {
	return github.Token{}, github.ErrNotFound
}

// Through the real handler map: a connected repo's push request reads modulo.yml
// with the config_sync reader (so the file cannot be read here and the request
// fails with that reason), instead of the "no reader configured" refusal that an
// unwired Files would give.
func TestChangeApplyIsWiredToTheConfigSyncReader(t *testing.T) {
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "p1")
	admin := testdb.User(t, pool, false)
	testdb.Member(t, pool, proj, admin, "admin")
	testdb.Installation(t, pool, 1, 10, "acme/site")
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO config_sources (project_id, repo_id, branch) VALUES ($1, 10, 'main')`, proj); err != nil {
		t.Fatal(err)
	}
	var id uuid.UUID
	if err := pool.QueryRow(ctx, `
INSERT INTO change_requests (project_id, kind, status, repo_id, branch, config_source_id, commit_sha, requested_by, plan_hash, decided_by, decided_at)
SELECT $1, 'push', 'applying', 10, 'main', id, repeat('a', 40), $2, repeat('b', 64), $2, now() FROM config_sources RETURNING id`, proj, admin).Scan(&id); err != nil {
		t.Fatal(err)
	}
	h := New(deps.Deps{Pool: pool, Q: db.New(pool), GitHub: noAccessGitHub{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	payload, _ := json.Marshal(contracts.ChangeApplyPayload{RequestID: id.String(), PlanHash: strings.Repeat("b", 64)})
	job := db.Job{
		Type: "change_apply", Payload: payload,
		ProjectID:   uuid.NullUUID{UUID: proj, Valid: true},
		RequestedBy: uuid.NullUUID{UUID: admin, Valid: true},
	}
	if err := h["change_apply"](ctx, job); err != nil {
		t.Fatalf("err = %v", err)
	}
	var st, e string
	if err := pool.QueryRow(ctx, `SELECT status, coalesce(error, '') FROM change_requests WHERE id = $1`, id).Scan(&st, &e); err != nil {
		t.Fatal(err)
	}
	if st != "failed" || e != "modulo.yml cannot be read at this commit, so nothing was applied." {
		t.Fatalf("status %q error %q", st, e)
	}
}
