//go:build integration

package db_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ashis05/modulo/agent/internal/testdb"
)

// Migration 00018: the stop request columns and the CHECK that keeps
// a stopped build from being queued or succeeding again. Up, down, up again.
func TestMigration18UpDownUp(t *testing.T) {
	f := newFix17(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot17(t), "db", "migrations", "00018_build_cancel.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatal("no Down section")
	}
	app := f.app(f.project(), "web")
	b := testdb.Build(t, f.pool, app)

	// The CHECK, as applied.
	f.must(`UPDATE builds SET status = 'running', started_at = now(), cancel_requested_at = now() WHERE id = $1`, b)
	for _, st := range []string{"queued", "succeeded"} {
		if err := f.exec(`UPDATE builds SET status = $2 WHERE id = $1`, b, st); err == nil {
			t.Fatalf("a stopped build could become %s", st)
		}
	}
	f.must(`UPDATE builds SET status = 'cancelled', finished_at = now() WHERE id = $1`, b)

	f.must(down)
	if testdb.Count(t, f.pool, `SELECT 1 FROM information_schema.columns WHERE table_name = 'builds' AND column_name LIKE 'cancel_requested%'`) != 0 {
		t.Fatal("columns still there after Down")
	}
	if testdb.Count(t, f.pool, `SELECT 1 FROM pg_constraint WHERE conname = 'builds_cancel_final'`) != 0 {
		t.Fatal("constraint still there after Down")
	}
	if testdb.Count(t, f.pool, `SELECT 1 FROM builds WHERE id = $1`, b) != 1 {
		t.Fatal("build lost")
	}
	f.must(up)
	if testdb.Count(t, f.pool, `SELECT 1 FROM information_schema.columns WHERE table_name = 'builds' AND column_name LIKE 'cancel_requested%'`) != 2 {
		t.Fatal("columns missing after Up again")
	}
}
