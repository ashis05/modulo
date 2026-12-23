//go:build integration

package dbmgr

import (
	"context"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

func insertDB(t *testing.T, q *db.Queries, project uuid.UUID, slug string) db.Database {
	t.Helper()
	row, err := q.CreateDatabase(context.Background(), db.CreateDatabaseParams{
		ProjectID: project, Slug: slug, Kind: "postgres", Version: "18", MemoryMb: 512, CpuMillis: 500, DiskQuotaMb: 1024, CreatedVia: "panel",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Ready and error rows must hold secrets (a CHECK).
	row, err = q.CompareAndSetDatabaseSecrets(context.Background(), db.CompareAndSetDatabaseSecretsParams{
		ID: row.ID, SealedPassword: []byte("a"), SealedRoPassword: []byte("b"), SealedRwPassword: []byte("c"),
		KeyID: pgtype.Text{String: "k", Valid: true}, ImageRef: pgtype.Text{String: "postgres:18-alpine@sha256:x", Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

// The SQL of TransitionDatabaseStatus names the marker text; it must be the
// same text dbmgr uses, and a status change must keep it.
func TestTransitionSQLKeepsTheRotationMarker(t *testing.T) {
	pool, _ := testdb.New(t)
	q := db.New(pool)
	ctx := context.Background()
	d := insertDB(t, q, testdb.Project(t, pool, "p-marker"), "main")
	if _, err := pool.Exec(ctx, `UPDATE databases SET status = 'ready', error = $2 WHERE id = $1`, d.ID, RotationMarker); err != nil {
		t.Fatal(err)
	}
	for _, to := range []string{"restarting", "error", "ready"} {
		n, err := q.TransitionDatabaseStatus(ctx, db.TransitionDatabaseStatusParams{
			ID: d.ID, FromStatuses: []string{"ready", "restarting", "error"}, ToStatus: to, Error: pgtype.Text{String: "boom", Valid: true},
		})
		if err != nil || n != 1 {
			t.Fatalf("%s: %d %v", to, n, err)
		}
		got, _ := q.GetDatabase(ctx, d.ID)
		if !RotationPending(got) || got.Status != to {
			t.Fatalf("after %s: status %s error %q", to, got.Status, got.Error.String)
		}
	}
	// Once the marker is cleared the status change sets or clears the error as before.
	if n, err := q.ClearDatabaseRotationMarker(ctx, db.ClearDatabaseRotationMarkerParams{ID: d.ID, Marker: RotationMarker}); err != nil || n != 1 {
		t.Fatalf("clear: %d %v", n, err)
	}
	if _, err := q.TransitionDatabaseStatus(ctx, db.TransitionDatabaseStatusParams{
		ID: d.ID, FromStatuses: []string{"ready"}, ToStatus: "error", Error: pgtype.Text{String: "boom", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.GetDatabase(ctx, d.ID); got.Error.String != "boom" {
		t.Fatalf("error %q", got.Error.String)
	}
}

// A project whose sibling database is creating or restarting must keep its network.
func TestInflightCountIncludesCreatingAndRestartingDatabases(t *testing.T) {
	pool, _ := testdb.New(t)
	q := db.New(pool)
	ctx := context.Background()
	project := testdb.Project(t, pool, "p-net")
	creating, deleting := insertDB(t, q, project, "one"), insertDB(t, q, project, "two")
	if _, err := pool.Exec(ctx, `UPDATE databases SET status = 'deleting' WHERE id = $1`, deleting.ID); err != nil {
		t.Fatal(err)
	}
	count := func() int64 {
		n, err := q.CountInflightDeploymentsForProject(ctx, db.CountInflightDeploymentsForProjectParams{ProjectID: project, ID: uuid.Nil})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 1 {
		t.Fatalf("a creating sibling must count, got %d", count())
	}
	for st, want := range map[string]int64{"restarting": 1, "ready": 0, "error": 0} {
		if _, err := pool.Exec(ctx, `UPDATE databases SET status = $2 WHERE id = $1`, creating.ID, st); err != nil {
			t.Fatal(err)
		}
		if got := count(); got != want {
			t.Fatalf("status %s: count %d, want %d", st, got, want)
		}
	}
}
