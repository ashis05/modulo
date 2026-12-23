//go:build integration

package releasectl

import (
	"context"
	"io"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/google/uuid"
)

// The command was copied into the run when it was created; if the app's command
// changed since, nothing runs.
func TestRollbackRefusesAChangedCommand(t *testing.T) {
	e := newEnv(t)
	run, job := e.rollbackRun(e.admin)
	e.exec(`UPDATE apps SET rollback_command = 'rm -rf /' WHERE id = $1`, e.web.id)
	if err := e.svc.Rollback(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "command_changed" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
	if len(e.fake.OneShotStreamCalls) != 0 {
		t.Fatal("a container ran with a changed command")
	}
}

// A panic inside the rollback must not leave the row running.
func TestRollbackPanicFailsTheRun(t *testing.T) {
	e := newEnv(t)
	e.runBoth(func(context.Context, dockerx.FakeOneShot, io.Writer, io.Writer) (int, error) {
		panic("boom")
	})
	run, job := e.rollbackRun(e.admin)
	if err := e.svc.Rollback(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "internal" || s.finished == nil {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
}

// A job without a requester can never be claimed; its queued row must not hold
// the app's one-action slot forever.
func TestJobWithoutRequesterFreesTheSlot(t *testing.T) {
	e := newEnv(t)
	run, job := e.rollbackRun(e.admin)
	e.exec(`UPDATE release_runs SET requested_by = NULL WHERE id = $1`, run)
	job.RequestedBy = uuid.NullUUID{}
	if err := e.svc.Rollback(context.Background(), job); !queue.IsPermanent(err) {
		t.Fatalf("err = %v", err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "not_allowed" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
}
