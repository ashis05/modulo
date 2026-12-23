//go:build integration

package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// The release step of a deploy, against a real database and the
// fake Docker.

func (e *tenv) setRelease(t *testing.T, command string, timeoutSeconds int) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(),
		`UPDATE apps SET release_command = $2, release_timeout_seconds = $3 WHERE id = $1`, e.app, command, timeoutSeconds); err != nil {
		t.Fatal(err)
	}
}

type runRow struct {
	status, kind             string
	command, errorCode       *string
	exitCode, logFrom, logTo *int
	started, finished        *time.Time
	deployment               *uuid.UUID
}

func (e *tenv) releaseRuns(t *testing.T) []runRow {
	t.Helper()
	rows, err := e.pool.Query(context.Background(),
		`SELECT status, kind, command, error_code, exit_code, log_from_seq, log_to_seq, started_at, finished_at, deployment_id
		   FROM release_runs WHERE app_id = $1 ORDER BY created_at, id`, e.app)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []runRow
	for rows.Next() {
		var r runRow
		if err := rows.Scan(&r.status, &r.kind, &r.command, &r.errorCode, &r.exitCode, &r.logFrom, &r.logTo, &r.started, &r.finished, &r.deployment); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func appContainers(e *tenv) []string {
	var out []string
	for name, c := range e.docker.Containers {
		if c.Spec.Labels[contracts.LabelApp] != "" && c.Spec.Labels[contracts.LabelRelease] != "1" && c.Spec.Labels[contracts.LabelProbe] != "1" {
			out = append(out, name)
		}
	}
	return out
}

func TestReleaseCommandSucceedsThenTheAppStarts(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "npx prisma migrate deploy", 120)
	e.docker.OneShotStreamBothFunc = func(_ context.Context, call dockerx.FakeOneShot, out, errw io.Writer) (int, error) {
		_, _ = io.WriteString(out, "applying migration 1\napplying mig")
		_, _ = io.WriteString(errw, "warning: slow\n")
		_, _ = io.WriteString(out, "ration 2\ndone")
		return 0, nil
	}
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if st, msg := e.status(t, id); st != "live" {
		t.Fatalf("status %s %q", st, msg)
	}
	calls := e.docker.OneShotStreamCalls
	if len(calls) != 1 {
		t.Fatalf("release runs = %d", len(calls))
	}
	spec := calls[0].Spec
	if spec.Name != ReleaseContainerName("web", id) || strings.Join(spec.Entrypoint, " ") != "/bin/sh -c" || spec.Cmd[0] != "npx prisma migrate deploy" {
		t.Fatalf("spec = %+v", spec)
	}
	if calls[0].Deadline != 120*time.Second {
		t.Fatalf("deadline = %v", calls[0].Deadline)
	}
	if p := dockerx.HardeningProblems(spec, false); len(p) > 0 || len(spec.Mounts) > 0 || spec.LogConfig.Type != "none" {
		t.Fatalf("release spec: %v %+v", p, spec)
	}
	if spec.Network != "proj_"+e.project.String() || spec.Aliases != nil || spec.RestartPolicy != "" {
		t.Fatalf("network/aliases/restart: %+v", spec)
	}
	log := e.logLines(t, id)
	for _, want := range []string{"Running the release command (timeout 120s)", "$ npx prisma migrate deploy", "applying migration 1", "applying migration 2", "warning: slow", "done", "release command finished"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log lacks %q:\n%s", want, log)
		}
	}
	// The release ran before the app container was started.
	if i, j := strings.Index(log, "release command finished"), strings.Index(log, "Starting "); i < 0 || j < i {
		t.Fatalf("order:\n%s", log)
	}
	runs := e.releaseRuns(t)
	if len(runs) != 1 {
		t.Fatalf("runs = %+v", runs)
	}
	r := runs[0]
	if r.status != "succeeded" || r.kind != "release" || r.exitCode == nil || *r.exitCode != 0 || r.errorCode != nil ||
		r.command == nil || *r.command != "npx prisma migrate deploy" || r.started == nil || r.finished == nil ||
		r.logFrom == nil || r.logTo == nil || *r.logTo < *r.logFrom || r.deployment == nil || *r.deployment != id {
		t.Fatalf("run = %+v", r)
	}
	if _, ok := e.docker.Containers[ContainerName("web", id)]; !ok {
		t.Fatal("the app container was not started")
	}
	if _, ok := e.docker.Containers[spec.Name]; ok {
		t.Fatal("the release container is still there")
	}
}

func TestReleaseCommandFailureKeepsTheOldVersion(t *testing.T) {
	e := setup(t)
	first := e.deployment(t)
	if err := e.run(first); err != nil {
		t.Fatal(err)
	}
	c1 := ContainerName("web", first)

	e.setRelease(t, "migrate", 0+60)
	e.docker.OneShotStreamBothFunc = func(_ context.Context, _ dockerx.FakeOneShot, out, errw io.Writer) (int, error) {
		_, _ = io.WriteString(errw, "ERROR: relation already exists\n")
		return 3, nil
	}
	second := e.deployment(t)
	if err := e.run(second); err != nil {
		t.Fatal(err)
	}
	st, msg := e.status(t, second)
	if st != "failed" || !strings.Contains(msg, "exit code 3") || strings.Contains(msg, "relation already exists") {
		t.Fatalf("status %s %q", st, msg)
	}
	if e.current(t) != first.String() || e.router.Routes["web"].ContainerName != c1 {
		t.Fatalf("current %s route %+v", e.current(t), e.router.Routes["web"])
	}
	if _, ok := e.docker.Containers[ContainerName("web", second)]; ok {
		t.Fatal("a container was created for the failed deployment")
	}
	if !e.docker.Containers[c1].Running {
		t.Fatal("the old container stopped")
	}
	if log := e.logLines(t, second); !strings.Contains(log, "ERROR: relation already exists") || !strings.Contains(log, "previous version is still serving") {
		t.Fatalf("log:\n%s", log)
	}
	r := e.releaseRuns(t)[0]
	if r.status != "failed" || r.exitCode == nil || *r.exitCode != 3 || r.errorCode == nil || *r.errorCode != contracts.ReleaseErrCommandFailed {
		t.Fatalf("run = %+v", r)
	}
	if len(appContainers(e)) != 1 {
		t.Fatalf("containers = %v", appContainers(e))
	}
}

func TestReleaseCommandTimeout(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "sleep 9999", 30)
	e.docker.OneShotStreamBothFunc = func(_ context.Context, _ dockerx.FakeOneShot, _, _ io.Writer) (int, error) {
		return 0, dockerx.ErrOneShotDeadline
	}
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	st, msg := e.status(t, id)
	if st != "failed" || !strings.Contains(msg, "within 30 seconds") {
		t.Fatalf("status %s %q", st, msg)
	}
	r := e.releaseRuns(t)[0]
	if r.status != "timed_out" || r.exitCode != nil || r.errorCode == nil || *r.errorCode != contracts.ReleaseErrTimedOut {
		t.Fatalf("run = %+v", r)
	}
	if len(appContainers(e)) != 0 {
		t.Fatalf("containers = %v", appContainers(e))
	}
}

func TestReleaseCommandCannotStart(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "migrate", 60)
	e.docker.OneShotStreamBothFunc = func(_ context.Context, _ dockerx.FakeOneShot, _, _ io.Writer) (int, error) {
		return 0, fmt.Errorf("%w: exec: \"/bin/sh\": no such file", dockerx.ErrOneShotNotStarted)
	}
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	st, msg := e.status(t, id)
	if st != "failed" || !strings.Contains(msg, "no /bin/sh") {
		t.Fatalf("status %s %q", st, msg)
	}
	if r := e.releaseRuns(t)[0]; r.status != "failed" || r.errorCode == nil || *r.errorCode != contracts.ReleaseErrNotStarted {
		t.Fatalf("run = %+v", r)
	}
}

func TestRollbackDeployDoesNotRunTheReleaseCommand(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "migrate", 60)
	id := e.deployment(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE deployments SET trigger = 'rollback' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	called := false
	e.rt.p.PreRelease = func(context.Context, PreReleaseInput) error { called = true; return nil }
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if st, msg := e.status(t, id); st != "live" {
		t.Fatalf("status %s %q", st, msg)
	}
	if len(e.docker.OneShotStreamCalls) != 0 || called || len(e.releaseRuns(t)) != 0 {
		t.Fatalf("release ran on a rollback: calls=%d hook=%v runs=%d", len(e.docker.OneShotStreamCalls), called, len(e.releaseRuns(t)))
	}
	if log := e.logLines(t, id); !strings.Contains(log, "Skipping the release command") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestNoReleaseCommandMeansNoRelease(t *testing.T) {
	e := setup(t)
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if len(e.docker.OneShotStreamCalls) != 0 || len(e.releaseRuns(t)) != 0 {
		t.Fatal("a release ran with no command")
	}
}

func TestReleaseOutputIsRedactedBeforeItIsStored(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "env", 60)
	e.rt.p.Env = fakeEnv{vars: map[string]string{"DATABASE_URL": "postgres://u:pw-s3cret-value@db/app"}}
	e.docker.OneShotStreamBothFunc = func(_ context.Context, _ dockerx.FakeOneShot, out, errw io.Writer) (int, error) {
		// The value is split across writes and across the two streams' timing.
		_, _ = io.WriteString(out, "url=postgres://u:pw-s3c")
		_, _ = io.WriteString(out, "ret-value@db/app\n")
		_, _ = io.WriteString(errw, "again postgres://u:pw-s3cret-value@db/app\n")
		return 0, nil
	}
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	log := e.logLines(t, id)
	if strings.Contains(log, "pw-s3cret-value") || !strings.Contains(log, "url=") {
		t.Fatalf("log:\n%s", log)
	}
	// And the env the container got is the app's, in the spec only.
	if got := strings.Join(e.docker.OneShotStreamCalls[0].Spec.Env, ","); !strings.Contains(got, "DATABASE_URL=postgres://u:pw-s3cret-value@db/app") {
		t.Fatalf("env = %s", got)
	}
}

func TestPreReleaseHookErrorBlocksTheRelease(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "migrate", 60)
	var got PreReleaseInput
	e.rt.p.PreRelease = func(_ context.Context, in PreReleaseInput) error {
		got = in
		in.Log("Snapshot of main-db failed")
		return errors.New("disk full")
	}
	id := e.deployment(t)
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	st, msg := e.status(t, id)
	if st != "failed" || !strings.Contains(msg, "snapshot") || strings.Contains(msg, "disk full") {
		t.Fatalf("status %s %q", st, msg)
	}
	if len(e.docker.OneShotStreamCalls) != 0 {
		t.Fatal("the release command ran after a failed snapshot")
	}
	r := e.releaseRuns(t)[0]
	if r.status != "failed" || r.errorCode == nil || *r.errorCode != contracts.ReleaseErrSnapshotFailed {
		t.Fatalf("run = %+v", r)
	}
	if got.RunID == uuid.Nil || got.D.DeploymentID != id {
		t.Fatalf("hook input = %+v", got)
	}
	if len(appContainers(e)) != 0 {
		t.Fatalf("containers = %v", appContainers(e))
	}
}

func TestPreReleaseHookRunsOnceBeforeTheCommand(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "migrate", 60)
	var order []string
	e.rt.p.PreRelease = func(context.Context, PreReleaseInput) error { order = append(order, "hook"); return nil }
	e.docker.OneShotStreamBothFunc = func(context.Context, dockerx.FakeOneShot, io.Writer, io.Writer) (int, error) {
		order = append(order, "command")
		return 0, nil
	}
	if err := e.run(e.deployment(t)); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "hook,command" {
		t.Fatalf("order = %v", order)
	}
}

// A cancelled job leaves the run cancelled and the deploy for the queue to
// retry; the retry runs the release again.
func TestReleaseCancelledByTheJobContext(t *testing.T) {
	e := setup(t)
	e.setRelease(t, "migrate", 60)
	ctx, cancel := context.WithCancel(context.Background())
	e.docker.OneShotStreamBothFunc = func(_ context.Context, _ dockerx.FakeOneShot, _, _ io.Writer) (int, error) {
		cancel()
		return 0, context.Canceled
	}
	id := e.deployment(t)
	err := e.rt.Deploy(ctx, dbJob(id))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if r := e.releaseRuns(t)[0]; r.status != "cancelled" || r.errorCode == nil || *r.errorCode != contracts.ReleaseErrCancelled || r.finished == nil {
		t.Fatalf("run = %+v", r)
	}
	if st, _ := e.status(t, id); st == "failed" || st == "live" {
		t.Fatalf("status = %s, want it left for a retry", st)
	}
	// The retry runs the release again.
	e.docker.OneShotStreamBothFunc = nil
	if err := e.run(id); err != nil {
		t.Fatal(err)
	}
	if runs := e.releaseRuns(t); len(runs) != 2 || runs[1].status != "succeeded" {
		t.Fatalf("runs = %+v", runs)
	}
}

func dbJob(id uuid.UUID) db.Job {
	return db.Job{Payload: []byte(fmt.Sprintf(`{"deployment_id":%q}`, id))}
}

// Reconcile does not treat a release container as an app container, and
// the startup recovery closes a run a crash left running.
func TestReconcileLeavesAReleaseContainerAloneAndRecoveryClosesRunningRuns(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	failed := e.deployment(t)
	if _, err := e.pool.Exec(ctx, `UPDATE deployments SET status = 'failed', finished_at = now() - interval '1 hour' WHERE id = $1`, failed); err != nil {
		t.Fatal(err)
	}
	net := "proj_" + e.project.String()
	name := ReleaseContainerName("web", failed)
	e.docker.Containers = map[string]*dockerx.FakeContainer{}
	e.docker.Containers[name] = &dockerx.FakeContainer{ID: "x-rel", Running: true, Networks: map[string]bool{net: true},
		Spec: dockerx.ContainerSpec{Name: name, Labels: map[string]string{
			contracts.LabelApp: "web", contracts.LabelDeployment: failed.String(), contracts.LabelRelease: "1"}}}
	if err := e.rt.Reconcile(ctx, db.Job{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.docker.Containers[name]; !ok {
		t.Fatal("reconcile removed a release container (it must leave it to the one-shot sweep)")
	}

	// A crash mid-release: the row is still running.
	if _, err := e.pool.Exec(ctx, `INSERT INTO release_runs (app_id, project_id, kind, deployment_id, status, command, log_from_seq, started_at)
		VALUES ($1, $2, 'release', $3, 'running', 'migrate', 4, now())`, e.app, e.project, failed); err != nil {
		t.Fatal(err)
	}
	RecoverReleaseRuns(ctx, e.rt.d)
	r := e.releaseRuns(t)[0]
	if r.status != "failed" || r.errorCode == nil || *r.errorCode != contracts.ReleaseErrInterrupted || r.finished == nil {
		t.Fatalf("run = %+v", r)
	}
}
