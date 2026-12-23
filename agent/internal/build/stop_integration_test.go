//go:build integration

package build

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Stopping a build. The panel writes cancel_requested_at; the agent
// polls it and ends the build as cancelled.

func (e *env) requestStop(t *testing.T) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE builds SET cancel_requested_at = now() WHERE id = $1`, e.build); err != nil {
		t.Fatal(err)
	}
}

func (e *env) noDeploy(t *testing.T) {
	t.Helper()
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM deployments`) + testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type = 'deploy'`); n != 0 {
		t.Fatalf("a stopped build left %d deploy rows", n)
	}
}

func (e *env) requireStopped(t *testing.T) {
	t.Helper()
	status, _, image, errMsg, _ := e.row(t)
	if status != "cancelled" || errMsg != stopMessage || image != "" {
		t.Fatalf("row = %q %q image %q", status, errMsg, image)
	}
	var fin *time.Time
	if err := e.pool.QueryRow(context.Background(), `SELECT finished_at FROM builds WHERE id = $1`, e.build).Scan(&fin); err != nil || fin == nil {
		t.Fatalf("finished_at = %v err %v", fin, err)
	}
	lines := e.lines(t)
	if len(lines) == 0 || lines[len(lines)-1] != stopMessage {
		t.Fatalf("last line = %v", lines)
	}
	e.noDeploy(t)
}

func TestStopWhileRunning(t *testing.T) {
	started := make(chan struct{})
	var e *env
	e = setup(t, time.Minute, func(ctx context.Context, p SolveParams) error {
		p.Sink.Write("compiling...")
		close(started)
		<-ctx.Done() // a real solve returns when its context ends
		return ctx.Err()
	})
	e.h.stopPoll = 20 * time.Millisecond
	go func() {
		<-started
		time.Sleep(60 * time.Millisecond)
		e.requestStop(t)
	}()
	begin := time.Now()
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatalf("a stopped build completes its job, got %v", err)
	}
	if time.Since(begin) > 10*time.Second {
		t.Fatal("stop took too long")
	}
	e.requireStopped(t)
	if e.gh.states() != "pending,error" {
		t.Fatalf("statuses = %s", e.gh.states())
	}
	// Temp dirs are gone.
	if ents, _ := os.ReadDir(e.h.d.Config.WorkDir); len(ents) != 0 {
		t.Fatalf("work dir not cleaned: %v", ents)
	}
}

func TestStopBeforeTheRunStarts(t *testing.T) {
	solved := false
	e := setup(t, time.Minute, func(context.Context, SolveParams) error { solved = true; return nil })
	// What the panel does to a queued build.
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE builds SET cancel_requested_at = now(), status = 'cancelled', finished_at = now(), error = 'Build stopped' WHERE id = $1`, e.build); err != nil {
		t.Fatal(err)
	}
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	if solved {
		t.Fatal("a cancelled build was built")
	}
	if status, _, _, _, _ := e.row(t); status != "cancelled" {
		t.Fatalf("status = %s", status)
	}
	e.noDeploy(t)
}

func TestRestartAfterStopRequestEndsCancelled(t *testing.T) {
	solved := false
	e := setup(t, time.Minute, func(context.Context, SolveParams) error { solved = true; return nil })
	// The agent died mid-build; a stop was requested; the job comes back.
	if _, err := e.pool.Exec(context.Background(), `UPDATE builds SET status = 'running', started_at = now() WHERE id = $1`, e.build); err != nil {
		t.Fatal(err)
	}
	e.requestStop(t)
	// The queue's retry reset must not queue it again.
	if err := e.h.d.Q.ResetBuildToQueued(context.Background(), uuid.MustParse(e.build)); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _, _ := e.row(t); status != "running" {
		t.Fatalf("reset moved a stopped build to %s", status)
	}
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	if solved {
		t.Fatal("restarted a stopped build")
	}
	e.requireStopped(t)
	// A manual build that never got to resolve its commit has no sha to post a status on.
	if e.gh.states() != "" {
		t.Fatalf("statuses = %s", e.gh.states())
	}
}

func TestStopJustBeforeFinishQueuesNoDeployment(t *testing.T) {
	var e *env
	e = setup(t, time.Minute, func(context.Context, SolveParams) error {
		// The stop lands after the image was pushed, before the poll saw it.
		e.requestStop(t)
		return nil
	})
	e.h.stopPoll = time.Hour
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	e.requireStopped(t)
}

func TestStoppedBuildCannotBeRetriedOrReaped(t *testing.T) {
	e := setup(t, time.Minute, func(context.Context, SolveParams) error { return nil })
	ctx := context.Background()
	id := uuid.MustParse(e.build)
	if _, err := e.pool.Exec(ctx, `UPDATE builds SET status = 'running', started_at = now() WHERE id = $1`, e.build); err != nil {
		t.Fatal(err)
	}
	e.requestStop(t)
	n, err := e.h.d.Q.StartBuild(ctx, id)
	if err != nil || n != 0 {
		t.Fatalf("StartBuild = %d, %v", n, err)
	}
	// Out of attempts (the reaper's path): it ends cancelled, not failed.
	if err := e.h.d.Q.FailBuildIfActive(ctx, db.FailBuildIfActiveParams{ID: id}); err != nil {
		t.Fatal(err)
	}
	if status, _, _, errMsg, _ := e.row(t); status != "cancelled" || errMsg != stopMessage {
		t.Fatalf("row = %s %q", status, errMsg)
	}
	// And the database itself refuses to bring it back.
	if _, err := e.pool.Exec(ctx, `UPDATE builds SET status = 'queued' WHERE id = $1`, e.build); err == nil {
		t.Fatal("the CHECK allowed a stopped build to be queued")
	}
}

func TestTimeoutAndShutdownAreNotStops(t *testing.T) {
	// A timeout with no stop request still reports timed_out.
	e := setup(t, 200*time.Millisecond, func(ctx context.Context, _ SolveParams) error {
		<-ctx.Done()
		return ctx.Err()
	})
	e.h.stopPoll = 20 * time.Millisecond
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _, _ := e.row(t); status != "timed_out" {
		t.Fatalf("status = %s", status)
	}
	// A shutdown with no stop request still returns the context error.
	ctx, cancel := context.WithCancel(context.Background())
	e2 := setup(t, time.Minute, func(c context.Context, _ SolveParams) error {
		cancel()
		<-c.Done()
		return c.Err()
	})
	e2.h.stopPoll = 20 * time.Millisecond
	if err := e2.h.run(ctx, e2.job); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if status, _, _, _, _ := e2.row(t); status != "running" {
		t.Fatalf("status = %s", status)
	}
}

func TestFailedStopPollIsNotAStop(t *testing.T) {
	e := setup(t, time.Minute, func(context.Context, SolveParams) error { return nil })
	e.h.stopPoll = 10 * time.Millisecond
	e.h.d.Q = db.New(failingDB{}) // every poll fails
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	called := false
	e.h.watchStop(ctx, uuid.MustParse(e.build), func() { called = true })
	if called {
		t.Fatal("a failed poll was treated as a stop")
	}
}

type failingDB struct{}

func (failingDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("db down")
}
func (failingDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) {
	return nil, errors.New("db down")
}
func (failingDB) QueryRow(context.Context, string, ...interface{}) pgx.Row { return failRow{} }
func (failingDB) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, errors.New("db down")
}

type failRow struct{}

func (failRow) Scan(...any) error { return errors.New("db down") }
