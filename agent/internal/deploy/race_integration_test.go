//go:build integration

package deploy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/keylock"
	"github.com/google/uuid"
)

func hasWrite(calls []string, slug string) bool {
	for _, c := range calls {
		if strings.HasPrefix(c, "Write "+slug+" ") {
			return true
		}
	}
	return false
}

// Reconcile running between the route write and the commit must not point
// the route back at the old container.
func TestReconcileInsideTheReloadWaitKeepsTheNewRoute(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	second := e.deployment(t)
	c2 := ContainerName("web", second)
	e.clock.onSleep = func(d time.Duration) {
		if d == ReloadWait {
			if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
				t.Error(err)
			}
		}
	}
	if err := e.run(second); err != nil {
		t.Fatal(err)
	}
	if st, _ := e.status(t, second); st != "live" {
		t.Fatalf("second = %s", st)
	}
	if got := e.router.Routes["web"].ContainerName; got != c2 {
		t.Fatalf("route points at %q, want the new container %q", got, c2)
	}
	if _, ok := e.docker.Containers[c2]; !ok {
		t.Fatal("the new container is gone")
	}
}

// A busy app is skipped, and a deleting app's route never comes back.
func TestReconcileLeavesDeletingAndBusyAppsAlone(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}

	_, unlock, err := keylock.Lock(ctx, e.pool, "deploy:"+e.app.String())
	if err != nil {
		t.Fatal(err)
	}
	e.router.Routes["web"] = Route{AppSlug: "web", ContainerName: "modulo-other", Port: 8080}
	before := len(e.router.Calls)
	if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	unlock()
	if hasWrite(e.router.Calls[before:], "web") || e.router.Routes["web"].ContainerName != "modulo-other" {
		t.Fatalf("reconcile touched the route of a busy app: %v", e.router.Calls[before:])
	}

	if _, err := e.pool.Exec(ctx, `UPDATE apps SET status = 'deleting' WHERE id = $1`, e.app); err != nil {
		t.Fatal(err)
	}
	before = len(e.router.Calls)
	if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	if hasWrite(e.router.Calls[before:], "web") {
		t.Fatalf("a deleting app's route was written: %v", e.router.Calls[before:])
	}
	if _, ok := e.router.Routes["web"]; ok {
		t.Fatal("route of a deleting app still there")
	}
}

// routeWatchDocker records every Remove of a container the route still targets.
type routeWatchDocker struct {
	dockerx.Docker
	e   *tenv
	bad []string
}

func (w *routeWatchDocker) Remove(ctx context.Context, name string) error {
	if w.e.router.Routes["web"].ContainerName == name {
		w.bad = append(w.bad, name)
	}
	return w.Docker.Remove(ctx, name)
}

// rolledBack runs a deploy whose COMMIT result is unknown, then makes the rows
// say it had rolled back: the old version is live, the route is on the new one.
func rolledBack(t *testing.T) (e *tenv, first, second uuid.UUID) {
	t.Helper()
	e = setup(t)
	ctx := context.Background()
	first = e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	second = e.deployment(t)
	e.rt.rereadFor, e.rt.rereadPause = 50*time.Millisecond, 10*time.Millisecond
	e.rt.afterCommit = func() error {
		_, _ = e.pool.Exec(ctx, `ALTER TABLE deployments RENAME TO deployments_x`)
		return errors.New("connection reset by peer")
	}
	err := e.run(second)
	_, _ = e.pool.Exec(ctx, `ALTER TABLE IF EXISTS deployments_x RENAME TO deployments`)
	e.rt.afterCommit = nil
	if err == nil {
		t.Fatal("setup: an unknown commit must be returned")
	}
	for _, q := range []string{
		`UPDATE deployments SET status='deploying', finished_at=NULL WHERE id='` + second.String() + `'`,
		`UPDATE deployments SET status='live', finished_at=NULL WHERE id='` + first.String() + `'`,
		`UPDATE apps SET current_deployment_id='` + first.String() + `' WHERE id='` + e.app.String() + `'`,
	} {
		if _, err := e.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	if e.router.Routes["web"].ContainerName != ContainerName("web", second) {
		t.Fatal("setup: the route is not on the new container")
	}
	return e, first, second
}

// The retry must put the route back on the running old version before it
// removes the container the route still targets.
func TestRetryAfterRolledBackUnknownCommitNeverRoutesToARemovedContainer(t *testing.T) {
	for _, healthy := range []bool{false, true} {
		name := "failing health check"
		if healthy {
			name = "passing health check"
		}
		t.Run(name, func(t *testing.T) {
			e, first, second := rolledBack(t)
			w := &routeWatchDocker{Docker: e.docker, e: e}
			e.rt.p.Docker = w
			if !healthy {
				e.docker.ProbeExit, e.docker.ProbeLogs = 1, "attempt 1: tcp connect failed (0 of 2 in a row)\ngave up after 60s"
			}
			if err := e.run(second); err != nil {
				t.Fatal(err)
			}
			if len(w.bad) > 0 {
				t.Fatalf("removed %v while the route still targeted it", w.bad)
			}
			want := ContainerName("web", first)
			if healthy {
				want = ContainerName("web", second)
			}
			if got := e.router.Routes["web"].ContainerName; got != want {
				t.Fatalf("route %q, want %q", got, want)
			}
		})
	}
}

// A status that cannot be read for a moment is read again for a while.
func TestLostCommitResultIsReadAgain(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	second := e.deployment(t)
	e.rt.rereadFor, e.rt.rereadPause = 5*time.Second, 20*time.Millisecond
	e.rt.afterCommit = func() error {
		_, _ = e.pool.Exec(ctx, `ALTER TABLE deployments RENAME TO deployments_x`)
		go func() {
			time.Sleep(200 * time.Millisecond)
			_, _ = e.pool.Exec(ctx, `ALTER TABLE deployments_x RENAME TO deployments`)
		}()
		return errors.New("connection reset by peer")
	}
	if err := e.run(second); err != nil {
		t.Fatalf("the status came back, want success: %v", err)
	}
	if st, _ := e.status(t, second); st != "live" {
		t.Fatalf("second = %s", st)
	}
	if _, ok := e.docker.Containers[ContainerName("web", second)]; !ok {
		t.Fatal("the live container was removed")
	}
}
