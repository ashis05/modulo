//go:build integration

package dbaccess

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
)

func (w *world) closeAudits(t *testing.T) int {
	t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_log WHERE action=$1`, auditWindowClose).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The audit row of a window that expired is not lost when converging fails:
// it is kept and written by the next pass that succeeds.
func TestExpiredWindowAuditSurvivesAFailedConverge(t *testing.T) {
	w := newWorld(t, "postgres")
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	win := w.window(l, time.Hour)
	if err := w.open(uid, win); err != nil {
		t.Fatal(err)
	}
	before := w.closeAudits(t)
	if _, err := w.pool.Exec(context.Background(), `UPDATE db_access_windows SET expires_at = now() - interval '1 second', created_at = now() - interval '3 hours' WHERE id=$1`, win); err != nil {
		t.Fatal(err)
	}
	good := w.s.Exec
	w.s.Exec = func(ctx context.Context, row db.Database, script string) (string, error) {
		return "", errors.New("the database refused")
	}
	if err := w.s.pass(context.Background(), false); err == nil {
		t.Fatal("setup: the failed converge was not reported")
	}
	w.s.Exec = good
	if err := w.s.pass(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := w.closeAudits(t); got != before+1 {
		t.Fatalf("close audit rows %d, want %d: the row of the closed window was lost", got, before+1)
	}
}

// A database that a job held during a sweep is swept on the next pass, not
// SweepEvery later.
func TestBusyDatabaseDuringASweepIsSweptNextPass(t *testing.T) {
	w := newWorld(t, "postgres")
	ml := &memLocker{}
	w.s.Locker = ml
	uid, l := w.login("a@example.com", "developer", "read")
	w.setup(uid, l)
	if err := w.open(uid, w.window(l, time.Hour)); err != nil {
		t.Fatal(err)
	}
	unlock, err := ml.Lock(context.Background(), "dbaccess:"+w.row.ID.String())
	if err != nil {
		t.Fatal(err)
	}
	if err := w.s.pass(context.Background(), true); err != nil {
		unlock()
		t.Fatal(err)
	}
	unlock()
	if !sweepMissed.Load() {
		t.Fatal("a sweep that skipped a busy database is counted as done: it would wait SweepEvery")
	}
	if err := w.s.pass(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if sweepMissed.Load() {
		t.Fatal("a complete sweep still counts as missed")
	}
}
