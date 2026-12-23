//go:build integration

package releasectl

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
)

func (e *env) runBoth(f func(ctx context.Context, call dockerx.FakeOneShot, out, errw io.Writer) (int, error)) {
	e.fake.OneShotStreamBothFunc = f
}

func TestRollbackCommandSucceeds(t *testing.T) {
	e := newEnv(t)
	e.runBoth(func(_ context.Context, _ dockerx.FakeOneShot, out, errw io.Writer) (int, error) {
		_, _ = io.WriteString(out, "reverting batch 4\nthe key is "+envSecret+"\n")
		_, _ = io.WriteString(errw, "warn: slow\n")
		return 0, nil
	})
	run, job := e.rollbackRun(e.admin)
	if err := e.svc.Rollback(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	s := e.state(run)
	if s.status != "succeeded" || s.exit == nil || *s.exit != 0 || s.code != nil || s.started == nil || s.finished == nil || s.logsFrom != nil {
		t.Fatalf("run = %+v", s)
	}
	calls := e.fake.OneShotStreamCalls
	if len(calls) != 1 {
		t.Fatalf("one-shot runs = %d", len(calls))
	}
	spec := calls[0].Spec
	if spec.Image != liveImage || strings.Join(spec.Entrypoint, " ") != "/bin/sh -c" || len(spec.Cmd) != 1 || spec.Cmd[0] != rollbackShell {
		t.Fatalf("spec = %+v", spec)
	}
	if calls[0].Deadline != 90*time.Second {
		t.Fatalf("deadline = %v, want the app's 90 s", calls[0].Deadline)
	}
	if p := dockerx.HardeningProblems(spec, false); len(p) > 0 || len(spec.Mounts) > 0 || spec.Aliases != nil || spec.LogConfig.Type != "none" {
		t.Fatalf("hardening: %v %+v", p, spec)
	}
	if spec.Network != "proj_"+e.proj.String() || spec.Labels["modulo.release"] != "1" {
		t.Fatalf("network/labels: %+v", spec)
	}
	// The app's env reached the container, and the twin is not the app container.
	env := strings.Join(spec.Env, "\n")
	if !strings.Contains(env, "API_KEY="+envSecret) || spec.Name == e.web.container {
		t.Fatalf("env/name: %v %s", spec.Env, spec.Name)
	}
	log := e.log(run)
	for _, want := range []string{"Running the rollback command (timeout 90s)", "$ " + rollbackShell, "reverting batch 4", "the key is [redacted]", "warn: slow", "finished (exit 0"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
	e.noSecrets(run)
	// The app keeps serving: nothing was stopped, removed or started.
	for _, c := range []string{"Stop ", "StopContainer", "StartContainer", "CreateAndStart"} {
		if e.calls(c) != 0 {
			t.Fatalf("a %s call was made: %v", c, e.fake.Calls)
		}
	}
	if !e.fake.Containers[e.web.container].Running {
		t.Fatal("the app is not running")
	}
	if n := e.count(`SELECT 1 FROM audit_log WHERE action = 'release.rollback' AND actor_id = $1 AND metadata->>'result' = 'succeeded' AND metadata->>'run_id' = $2`, e.admin, run.String()); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
	// No snapshot and no safety copy are taken by a rollback command.
	if n := e.count(`SELECT 1 FROM release_snapshots`); n != 0 {
		t.Fatalf("snapshots = %d", n)
	}
}

func TestRollbackCommandFailureAndTimeout(t *testing.T) {
	cases := []struct {
		name   string
		fn     func(ctx context.Context, call dockerx.FakeOneShot, out, errw io.Writer) (int, error)
		status string
		code   string
		exit   int
	}{
		{"exit 3", func(_ context.Context, _ dockerx.FakeOneShot, out, _ io.Writer) (int, error) {
			_, _ = io.WriteString(out, "boom\n")
			return 3, nil
		}, "failed", "command_failed", 3},
		{"timeout", func(ctx context.Context, _ dockerx.FakeOneShot, _, _ io.Writer) (int, error) {
			<-ctx.Done()
			return 0, nil
		}, "timed_out", "timed_out", -1},
		{"no shell in the image", func(context.Context, dockerx.FakeOneShot, io.Writer, io.Writer) (int, error) {
			return 0, dockerx.ErrOneShotNotStarted
		}, "failed", "not_started", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.runBoth(tc.fn)
			e.exec(`UPDATE apps SET release_timeout_seconds = 30 WHERE id = $1`, e.web.id)
			run, job := e.rollbackRun(e.admin)
			ctx := context.Background()
			if tc.name == "timeout" {
				// The fake gives the call its deadline; a 30 s wait is too long for a test, so
				// cancel the run's own ctx through a short deadline on the fake call.
				e.runBoth(func(_ context.Context, call dockerx.FakeOneShot, _, _ io.Writer) (int, error) {
					return 0, dockerx.ErrOneShotDeadline
				})
			}
			if err := e.svc.Rollback(ctx, job); err != nil {
				t.Fatal(err)
			}
			s := e.state(run)
			if s.status != tc.status || s.codeStr() != tc.code || s.finished == nil {
				t.Fatalf("run = %+v code %q", s, s.codeStr())
			}
			if tc.exit >= 0 && (s.exit == nil || *s.exit != tc.exit) {
				t.Fatalf("exit = %v", s.exit)
			}
			e.noSecrets(run)
			// The slot is free again: a second action can be queued.
			if n := e.count(`SELECT 1 FROM release_runs WHERE status IN ('queued', 'running')`); n != 0 {
				t.Fatalf("open runs = %d", n)
			}
		})
	}
}

func TestRollbackRefusals(t *testing.T) {
	t.Run("no rollback command", func(t *testing.T) {
		e := newEnv(t)
		e.exec(`UPDATE apps SET rollback_command = NULL WHERE id = $1`, e.web.id)
		run, job := e.rollbackRun(e.admin)
		if err := e.svc.Rollback(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		if s := e.state(run); s.status != "failed" || s.codeStr() != "no_command" {
			t.Fatalf("run = %+v %s", s, s.codeStr())
		}
		if len(e.fake.OneShotStreamCalls) != 0 {
			t.Fatal("a container ran")
		}
	})
	t.Run("no live deployment", func(t *testing.T) {
		e := newEnv(t)
		e.exec(`UPDATE apps SET current_deployment_id = NULL WHERE id = $1`, e.web.id)
		run, job := e.rollbackRun(e.admin)
		_ = e.svc.Rollback(context.Background(), job)
		if s := e.state(run); s.status != "failed" || s.codeStr() != "not_live" {
			t.Fatalf("run = %+v %s", s, s.codeStr())
		}
	})
	t.Run("a deploy is in progress", func(t *testing.T) {
		e := newEnv(t)
		var build string
		_ = build
		e.exec(`INSERT INTO deployments (app_id, build_id, trigger, status, image_ref) SELECT $1, build_id, 'push', 'deploying', 'x' FROM deployments WHERE app_id = $1 LIMIT 1`, e.web.id)
		run, job := e.rollbackRun(e.admin)
		_ = e.svc.Rollback(context.Background(), job)
		if s := e.state(run); s.status != "failed" || s.codeStr() != "busy" {
			t.Fatalf("run = %+v %s", s, s.codeStr())
		}
		if len(e.fake.OneShotStreamCalls) != 0 {
			t.Fatal("a container ran during a deploy")
		}
	})
	t.Run("the requester lost the role", func(t *testing.T) {
		e := newEnv(t)
		run, job := e.rollbackRun(e.dev) // a developer's job that got past the queue
		_ = e.svc.Rollback(context.Background(), job)
		if s := e.state(run); s.status != "failed" || s.codeStr() != "not_allowed" {
			t.Fatalf("run = %+v %s", s, s.codeStr())
		}
		if len(e.fake.OneShotStreamCalls) != 0 {
			t.Fatal("a developer's rollback ran")
		}
	})
	t.Run("the job names another project's run", func(t *testing.T) {
		e := newEnv(t)
		run, job := e.rollbackRun(e.admin)
		other := e.job("release_rollback", run, e.admin)
		other.ProjectID.UUID = e.newProject()
		err := e.svc.Rollback(context.Background(), other)
		if !queue.IsPermanent(err) {
			t.Fatalf("err = %v", err)
		}
		if s := e.state(run); s.status != "queued" {
			t.Fatalf("the row was touched: %+v", s)
		}
		_ = job
	})
	t.Run("a different requester than the row's", func(t *testing.T) {
		e := newEnv(t)
		run, _ := e.rollbackRun(e.admin)
		other := e.job("release_rollback", run, e.dev)
		if err := e.svc.Rollback(context.Background(), other); !queue.IsPermanent(err) {
			t.Fatalf("err = %v", err)
		}
		if s := e.state(run); s.status != "queued" {
			t.Fatalf("the row was touched: %+v", s)
		}
	})
	t.Run("a restore job on a rollback run", func(t *testing.T) {
		e := newEnv(t)
		run, _ := e.rollbackRun(e.admin)
		wrong := e.job("release_restore", run, e.admin)
		if err := e.svc.Restore(context.Background(), wrong); !queue.IsPermanent(err) {
			t.Fatalf("err = %v", err)
		}
		if s := e.state(run); s.status != "queued" {
			t.Fatalf("the row was touched: %+v", s)
		}
	})
}

func TestReplayedRollbackJobRunsOnce(t *testing.T) {
	e := newEnv(t)
	e.runBoth(func(_ context.Context, _ dockerx.FakeOneShot, out, _ io.Writer) (int, error) {
		_, _ = io.WriteString(out, "once\n")
		return 0, nil
	})
	run, job := e.rollbackRun(e.admin)
	for i := 0; i < 3; i++ {
		if err := e.svc.Rollback(context.Background(), job); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(e.fake.OneShotStreamCalls); n != 1 {
		t.Fatalf("the command ran %d times", n)
	}
	if s := e.state(run); s.status != "succeeded" {
		t.Fatalf("run = %+v", s)
	}
	if n := e.count(`SELECT 1 FROM audit_log WHERE action = 'release.rollback'`); n != 1 {
		t.Fatalf("audit rows = %d", n)
	}
}

func TestSecondActionForTheAppIsRefusedByTheIndex(t *testing.T) {
	e := newEnv(t)
	e.rollbackRun(e.admin)
	_, err := e.pool.Exec(context.Background(),
		`INSERT INTO release_runs (app_id, project_id, kind, status, command, requested_by) VALUES ($1, $2, 'rollback_command', 'queued', 'x', $3)`, e.web.id, e.proj, e.admin)
	if err == nil {
		t.Fatal("two queued actions for one app were accepted")
	}
}

func TestRollbackInterruptedByShutdownIsCancelled(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	e.runBoth(func(c context.Context, _ dockerx.FakeOneShot, _, _ io.Writer) (int, error) {
		cancel()
		<-c.Done()
		return 0, errors.New("killed")
	})
	run, job := e.rollbackRun(e.admin)
	if err := e.svc.Rollback(ctx, job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "cancelled" || s.codeStr() != "cancelled" {
		t.Fatalf("run = %+v %s", s, s.codeStr())
	}
}
