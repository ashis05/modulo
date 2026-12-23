package testdb

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// User inserts a user who passes the sign-in gate: they have a GitHub login
// and an allow rule for it. Use Block or DropAllow to take that away.
func User(t testing.TB, pool *pgxpool.Pool, admin bool) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	email := uuid.NewString() + "@example.test"
	login := "u-" + uuid.NewString()
	must(t, pool.QueryRow(context.Background(),
		`INSERT INTO users (name, email, login, is_platform_admin) VALUES ('t', $1, $2, $3) RETURNING id`, email, login, admin).Scan(&id))
	_, err := pool.Exec(context.Background(),
		`INSERT INTO access_rules (kind, match_type, value) VALUES ('allow', 'github_login', $1)`, login)
	must(t, err)
	return id
}

// Block adds a block rule for the user's GitHub login.
func Block(t testing.TB, pool *pgxpool.Pool, user uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO access_rules (kind, match_type, value) SELECT 'block', 'github_login', lower(login) FROM users WHERE id = $1`, user)
	must(t, err)
}

// DropAllow removes the allow rule User made for the user's GitHub login.
func DropAllow(t testing.TB, pool *pgxpool.Pool, user uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`DELETE FROM access_rules WHERE kind = 'allow' AND match_type = 'github_login' AND value = (SELECT lower(login) FROM users WHERE id = $1)`, user)
	must(t, err)
}

// Project inserts a project.
func Project(t testing.TB, pool *pgxpool.Pool, slug string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	must(t, pool.QueryRow(context.Background(),
		`INSERT INTO projects (slug, name) VALUES ($1, $1) RETURNING id`, slug).Scan(&id))
	return id
}

// Member gives a user a role in a project.
func Member(t testing.TB, pool *pgxpool.Pool, project, user uuid.UUID, role string) {
	t.Helper()
	_, err := pool.Exec(context.Background(),
		`INSERT INTO memberships (project_id, user_id, role) VALUES ($1, $2, $3)`, project, user, role)
	must(t, err)
}

// Installation inserts an installation and one repo.
func Installation(t testing.TB, pool *pgxpool.Pool, installationID, repoID int64, fullName string) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO github_installations (installation_id, account_login, account_type) VALUES ($1, 'acme', 'User')`, installationID)
	must(t, err)
	_, err = pool.Exec(ctx, `INSERT INTO github_repos (repo_id, installation_id, full_name, private, default_branch) VALUES ($1, $2, $3, true, 'main')`, repoID, installationID, fullName)
	must(t, err)
}

// App inserts an app on a repo.
func App(t testing.TB, pool *pgxpool.Pool, project uuid.UUID, slug string, repoID int64, branch string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	must(t, pool.QueryRow(context.Background(),
		`INSERT INTO apps (project_id, slug, name, repo_id, production_branch) VALUES ($1, $2, $2, $3, $4) RETURNING id`,
		project, slug, repoID, branch).Scan(&id))
	return id
}

// Build inserts a manual build for an app and returns its id.
func Build(t testing.TB, pool *pgxpool.Pool, app uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	must(t, pool.QueryRow(context.Background(),
		`INSERT INTO builds (app_id, trigger) VALUES ($1, 'manual') RETURNING id`, app).Scan(&id))
	return id
}

// Job inserts a job and returns its id.
func Job(t testing.TB, pool *pgxpool.Pool, typ, payload string, project, requestedBy *uuid.UUID) int64 {
	t.Helper()
	var id int64
	must(t, pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ($1, $2::jsonb, $3, $4) RETURNING id`,
		typ, payload, project, requestedBy).Scan(&id))
	return id
}

// JobRow is the part of a job the tests look at.
type JobRow struct {
	Status   string
	Attempts int
	Error    string
	LockedBy string
}

// GetJob reads a job.
func GetJob(t testing.TB, pool *pgxpool.Pool, id int64) JobRow {
	t.Helper()
	var r JobRow
	must(t, pool.QueryRow(context.Background(),
		`SELECT status, attempts, coalesce(error, ''), coalesce(locked_by, '') FROM jobs WHERE id = $1`, id).
		Scan(&r.Status, &r.Attempts, &r.Error, &r.LockedBy))
	return r
}

// Count runs a count query.
func Count(t testing.TB, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	var n int
	must(t, pool.QueryRow(context.Background(), fmt.Sprintf("SELECT count(*) FROM (%s) q", query), args...).Scan(&n))
	return n
}
