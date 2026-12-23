//go:build integration

package backup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Migration 7: the constraints that carry rules, and the queries built on them.

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
}

func mustFail(t *testing.T, pool *pgxpool.Pool, want string, sql string, args ...any) {
	t.Helper()
	_, err := pool.Exec(context.Background(), sql, args...)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want an error mentioning %q, got %v\n%s", want, err, sql)
	}
}

const insTarget = `INSERT INTO project_backup_targets (project_id, endpoint, bucket, prefix, sealed_credentials, key_id, age_recipient, recipient_fingerprint)
	VALUES ($1, $2, $3, $4, $5, 'k', $6, 'abcdef012345')`

func TestMigration7TargetConstraints(t *testing.T) {
	pool, _ := testdb.New(t)
	p := testdb.Project(t, pool, "p")
	sealed := make([]byte, 80)
	rec := newKey(t).Recipient().String()
	ep := "https://acct.r2.cloudflarestorage.com"

	for _, bad := range []struct{ name, endpoint, bucket, prefix, rec string }{
		{"http endpoint", "http://x.example", "bucket-1", "modulo/", rec},
		{"userinfo", "https://u:p@x.example", "bucket-1", "modulo/", rec},
		{"path in endpoint", ep + "/x", "bucket-1", "modulo/", rec},
		{"query in endpoint", ep + "?a=1", "bucket-1", "modulo/", rec},
		{"upper-case bucket", ep, "Bucket", "modulo/", rec},
		{"short bucket", ep, "ab", "modulo/", rec},
		{"bucket with ..", ep, "my..bucket", "modulo/", rec},
		{"prefix with ..", ep, "bucket-1", "a/../b/", rec},
		{"prefix without a slash", ep, "bucket-1", "modulo", rec},
		{"prefix from the root", ep, "bucket-1", "/modulo/", rec},
		{"empty prefix", ep, "bucket-1", "", rec},
		{"bad recipient", ep, "bucket-1", "modulo/", "age1notvalid"},
		{"private key as recipient", ep, "bucket-1", "modulo/", newKey(t).String()},
	} {
		t.Run(bad.name, func(t *testing.T) {
			mustFail(t, pool, "violates", insTarget, p, bad.endpoint, bad.bucket, bad.prefix, sealed, bad.rec)
		})
	}
	mustExec(t, pool, insTarget, p, ep, "bucket-1", "modulo/", sealed, rec)
	// One target per project.
	mustFail(t, pool, "duplicate", insTarget, p, ep, "bucket-2", "modulo/", sealed, rec)
	// A test result has a time with it.
	mustFail(t, pool, "test_shape", `UPDATE project_backup_targets SET test_ok = true WHERE project_id = $1`, p)
	mustFail(t, pool, "violates", `UPDATE project_backup_targets SET tested_at = now(), test_ok = false, test_error_code = 'Not A Code' WHERE project_id = $1`, p)
	mustExec(t, pool, `UPDATE project_backup_targets SET tested_at = now(), test_ok = false, test_error_code = 'auth_failed' WHERE project_id = $1`, p)
	// Deleting the project removes the target (the project owns the bucket link).
	mustExec(t, pool, `DELETE FROM projects WHERE id = $1`, p)
	if n := testdb.Count(t, pool, `SELECT 1 FROM project_backup_targets`); n != 0 {
		t.Fatalf("%d targets left", n)
	}
}

func insDatabase(t *testing.T, pool *pgxpool.Pool, project uuid.UUID, slug string) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := pool.QueryRow(context.Background(),
		`INSERT INTO databases (project_id, slug, kind, version, memory_mb, cpu_millis, disk_quota_mb) VALUES ($1, $2, 'postgres', '18', 128, 200, 256) RETURNING id`,
		project, slug).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestMigration7Backups(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	q := db.New(pool)
	p := testdb.Project(t, pool, "p")
	dbID := insDatabase(t, pool, p, "main")

	b, err := q.InsertBackup(ctx, db.InsertBackupParams{ProjectID: p, DatabaseID: dbID, DatabaseSlug: "main", DatabaseKind: "postgres", Kind: "manual"})
	if err != nil || b.Status != "queued" {
		t.Fatalf("%+v %v", b, err)
	}
	// One open backup per database.
	if _, err := q.InsertBackup(ctx, db.InsertBackupParams{ProjectID: p, DatabaseID: dbID, DatabaseSlug: "main", DatabaseKind: "postgres", Kind: "daily"}); err == nil {
		t.Fatal("a second open backup of the same database must be refused")
	}
	other := insDatabase(t, pool, p, "other")
	if _, err := q.InsertBackup(ctx, db.InsertBackupParams{ProjectID: p, DatabaseID: other, DatabaseSlug: "other", DatabaseKind: "postgres", Kind: "daily"}); err != nil {
		t.Fatalf("another database may back up at the same time: %v", err)
	}
	// queued -> running once; a done row needs its object.
	if _, err := q.StartBackup(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.StartBackup(ctx, b.ID); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a running backup cannot be started again: %v", err)
	}
	mustFail(t, pool, "backups_done_has_object", `UPDATE backups SET status = 'done' WHERE id = $1`, b.ID)
	n, err := q.FinishBackupDone(ctx, db.FinishBackupDoneParams{ID: b.ID})
	if err == nil {
		t.Fatalf("finishing without an object must fail the CHECK (rows %d)", n)
	}
	mustExec(t, pool, `UPDATE backups SET status = 'done', object_key = 'modulo/x', size_bytes = 5, sha256 = decode(repeat('ab', 32), 'hex') WHERE id = $1`, b.ID)

	// The history survives the database: no foreign key on database_id.
	mustExec(t, pool, `DELETE FROM databases WHERE id = $1`, dbID)
	if n := testdb.Count(t, pool, `SELECT 1 FROM backups WHERE id = $1`, b.ID); n != 1 {
		t.Fatalf("the backup row went with its database")
	}
	// A finished backup of a deleted database no longer blocks a new database's slug... and is prunable.
	rows, err := q.ListPrunableBackups(ctx, db.ListPrunableBackupsParams{DatabaseID: dbID, Kind: "manual"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("%v %v", rows, err)
	}
	if n, err := q.MarkBackupPruned(ctx, b.ID); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	// The project goes: its backups go.
	mustExec(t, pool, `DELETE FROM databases WHERE project_id = $1`, p)
	mustExec(t, pool, `DELETE FROM projects WHERE id = $1`, p)
	if n := testdb.Count(t, pool, `SELECT 1 FROM backups`); n != 0 {
		t.Fatalf("%d backups left", n)
	}
}

func TestMigration7RestoreKeyIsHandedOverOnce(t *testing.T) {
	pool, _ := testdb.New(t)
	ctx := context.Background()
	q := db.New(pool)
	p := testdb.Project(t, pool, "p")
	user := testdb.User(t, pool, false)
	dbID := insDatabase(t, pool, p, "main")
	b, err := q.InsertBackup(ctx, db.InsertBackupParams{ProjectID: p, DatabaseID: dbID, DatabaseSlug: "main", DatabaseKind: "postgres", Kind: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	var rid uuid.UUID
	if err := pool.QueryRow(ctx, `INSERT INTO restore_requests (project_id, backup_id, target, user_id, sealed_input, key_id) VALUES ($1, $2, 'scratch', $3, $4, 'k') RETURNING id`,
		p, b.ID, user, []byte("sealed-private-key")).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	got, err := q.ClaimRestoreRequest(ctx, rid)
	if err != nil || string(got.SealedInput) != "sealed-private-key" {
		t.Fatalf("claim: %+v %v", got, err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM restore_requests WHERE id = $1 AND sealed_input IS NOT NULL`, rid); n != 0 {
		t.Fatal("the sealed key is still in the row after it was claimed")
	}
	if _, err := q.ClaimRestoreRequest(ctx, rid); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("a second claim must find nothing: %v", err)
	}
	// A finished row can never hold a key.
	mustExec(t, pool, `UPDATE restore_requests SET status = 'queued', sealed_input = $2 WHERE id = $1`, rid, []byte("k"))
	mustFail(t, pool, "no_key_when_finished", `UPDATE restore_requests SET status = 'failed' WHERE id = $1`, rid)
	if n, err := q.FinishRestoreRequest(ctx, db.FinishRestoreRequestParams{ID: rid, Status: "failed"}); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if n := testdb.Count(t, pool, `SELECT 1 FROM restore_requests WHERE id = $1 AND sealed_input IS NOT NULL`, rid); n != 0 {
		t.Fatal("finishing must clear the key")
	}
	// The sweep clears a key the agent never opened.
	mustExec(t, pool, `UPDATE restore_requests SET status = 'queued', sealed_input = $2, created_at = now() - interval '11 minutes' WHERE id = $1`, rid, []byte("k"))
	if n, err := q.SweepRestoreInputs(ctx); err != nil || n != 1 {
		t.Fatalf("sweep: %d %v", n, err)
	}
}

func TestMigration7Dumps(t *testing.T) {
	pool, _ := testdb.New(t)
	p := testdb.Project(t, pool, "p")
	p2 := testdb.Project(t, pool, "p2")
	dbID := insDatabase(t, pool, p, "main")
	ins := `INSERT INTO db_dumps (project_id, database_id, status) VALUES ($1, $2, $3) RETURNING id`
	var d1 uuid.UUID
	if err := pool.QueryRow(context.Background(), ins, p, dbID, "queued").Scan(&d1); err != nil {
		t.Fatal(err)
	}
	// One open dump per database; a database of another project cannot be named.
	mustFail(t, pool, "duplicate", `INSERT INTO db_dumps (project_id, database_id) VALUES ($1, $2)`, p, dbID)
	// Chunks go with the dump, the table is unlogged, and the key input never outlives a run.
	mustExec(t, pool, `INSERT INTO db_dump_chunks (dump_id, seq, sealed_body) VALUES ($1, 0, $2)`, d1, []byte("ciphertext"))
	mustFail(t, pool, "db_dumps_no_input_when_finished", `UPDATE db_dumps SET sealed_input = $2, status = 'ready' WHERE id = $1`, d1, []byte("k"))
	var persistence string
	if err := pool.QueryRow(context.Background(), `SELECT relpersistence::text FROM pg_class WHERE relname = 'db_dump_chunks'`).Scan(&persistence); err != nil || persistence != "u" {
		t.Fatalf("db_dump_chunks must be UNLOGGED (relpersistence %q, %v)", persistence, err)
	}
	var storage string
	if err := pool.QueryRow(context.Background(), `SELECT attstorage::text FROM pg_attribute WHERE attrelid = 'db_dump_chunks'::regclass AND attname = 'sealed_body'`).Scan(&storage); err != nil || storage != "e" {
		t.Fatalf("sealed_body must be STORAGE EXTERNAL (%q, %v)", storage, err)
	}
	mustExec(t, pool, `UPDATE db_dumps SET status = 'done' WHERE id = $1`, d1)
	mustFail(t, pool, "foreign key", `INSERT INTO db_dumps (project_id, database_id) VALUES ($1, $2)`, p2, dbID)
	mustExec(t, pool, `DELETE FROM db_dumps WHERE id = $1`, d1)
	if n := testdb.Count(t, pool, `SELECT 1 FROM db_dump_chunks`); n != 0 {
		t.Fatalf("%d chunks left after their dump was deleted", n)
	}
	// Deleting the database deletes its dumps.
	mustExec(t, pool, `INSERT INTO db_dumps (project_id, database_id) VALUES ($1, $2)`, p, dbID)
	mustExec(t, pool, `DELETE FROM databases WHERE id = $1`, dbID)
	if n := testdb.Count(t, pool, `SELECT 1 FROM db_dumps`); n != 0 {
		t.Fatalf("%d dumps left", n)
	}
	// The delete-blocked column takes fixed codes only.
	d2 := insDatabase(t, pool, p, "second")
	mustFail(t, pool, "violates", `UPDATE databases SET delete_blocked_code = 'Some Message' WHERE id = $1`, d2)
	mustExec(t, pool, `UPDATE databases SET delete_blocked_code = 'dump_failed' WHERE id = $1`, d2)
}
