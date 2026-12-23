//go:build integration

package build

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/config"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/github"
	"github.com/ashis05/modulo/agent/internal/logsink"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testSha = "0123456789abcdef0123456789abcdef01234567"

type fakeGH struct {
	mu       sync.Mutex
	statuses []github.Status
	tokReqs  []string
}

func (f *fakeGH) InstallationToken(_ context.Context, _ int64, repo string) (github.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tokReqs = append(f.tokReqs, repo)
	return github.NewToken("ghs_" + strings.Repeat("t", 30)), nil
}
func (f *fakeGH) HeadCommit(context.Context, github.Token, string, string) (github.Commit, error) {
	return github.Commit{SHA: testSha, Message: "hello world"}, nil
}
func (f *fakeGH) CreateStatus(_ context.Context, _ github.Token, _, sha string, st github.Status) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = append(f.statuses, st)
	return nil
}
func (f *fakeGH) states() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var s []string
	for _, x := range f.statuses {
		s = append(s, x.State)
	}
	return strings.Join(s, ",")
}

type env struct {
	pool  *pgxpool.Pool
	build string
	gh    *fakeGH
	h     *handler
	job   db.Job
}

func setup(t *testing.T, timeout time.Duration, solve func(context.Context, SolveParams) error) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	proj := testdb.Project(t, pool, "proj")
	testdb.Installation(t, pool, 5, 50, "acme/site")
	app := testdb.App(t, pool, proj, "web", 50, "main")
	b := testdb.Build(t, pool, app)
	gh := &fakeGH{}
	cfg := config.Config{
		RegistryPushHost: "registry:5000", RegistryPullHost: "127.0.0.1:5000", RegistryUser: "modulo",
		RegistryPassword: config.NewSecret("hunter2-registry"), PanelBaseURL: "https://modulo.test",
		WorkDir: t.TempDir(), BuildTimeout: timeout, RailpackBin: "/nonexistent/railpack",
	}
	log := slog.New(slog.DiscardHandler)
	d := deps.Deps{Pool: pool, Q: db.New(pool), Config: cfg, Log: log, BuildKitAddr: "unix:///none", GitHub: gh}
	h := &handler{d: d, log: log, gitBase: "https://example.invalid", h: hooks{
		Clone: func(_ context.Context, p CloneParams) error {
			if err := os.MkdirAll(p.Dir, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(p.Dir, "Dockerfile"), []byte("FROM scratch"), 0o644)
		},
		Prepare: func(context.Context, string, string, string, *logsink.Sink) error { return errors.New("unused") },
		Solve:   solve,
		Store:   logsink.PgStore{Pool: pool},
	}}
	return &env{pool: pool, build: b.String(), gh: gh, h: h,
		job: db.Job{Payload: []byte(fmt.Sprintf(`{"build_id":%q}`, b.String()))}}
}

func (e *env) row(t *testing.T) (status, mode, image, errMsg, sha string) {
	t.Helper()
	var m, i, er, s *string
	err := e.pool.QueryRow(context.Background(),
		`SELECT status, mode, image_ref, error, commit_sha FROM builds WHERE id = $1`, e.build).Scan(&status, &m, &i, &er, &s)
	if err != nil {
		t.Fatal(err)
	}
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	return status, deref(m), deref(i), deref(er), deref(s)
}

func (e *env) lines(t *testing.T) []string {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT seq, line FROM build_log_lines WHERE build_id = $1 ORDER BY seq`, e.build)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for i := 0; rows.Next(); i++ {
		var seq int
		var line string
		if err := rows.Scan(&seq, &line); err != nil {
			t.Fatal(err)
		}
		if seq != i {
			t.Fatalf("seq %d at position %d: not contiguous from 0", seq, i)
		}
		out = append(out, line)
	}
	return out
}

func TestBuildSucceeds(t *testing.T) {
	var gotRef string
	e := setup(t, time.Minute, func(_ context.Context, p SolveParams) error {
		gotRef = p.PushRef
		p.Sink.Write("compiling with token ghs_" + strings.Repeat("t", 30))
		return nil
	})
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	status, mode, image, errMsg, sha := e.row(t)
	if status != "succeeded" || mode != "dockerfile" || errMsg != "" || sha != testSha {
		t.Fatalf("row = %s %s %q %s", status, mode, errMsg, sha)
	}
	if want := "127.0.0.1:5000/proj/web:" + testSha; image != want {
		t.Fatalf("image_ref = %q, want %q", image, want)
	}
	if want := "registry:5000/proj/web:" + testSha; gotRef != want {
		t.Fatalf("pushed ref = %q, want %q", gotRef, want)
	}
	// A successful build of an active app queues a deployment, and the final
	// state is posted by the deploy job, so the build posts pending.
	if e.gh.states() != "pending,pending" {
		t.Fatalf("statuses = %s", e.gh.states())
	}
	var depStatus, depTrigger, depImage string
	err := e.pool.QueryRow(context.Background(),
		`SELECT status, trigger, image_ref FROM deployments WHERE build_id = $1`, e.build).Scan(&depStatus, &depTrigger, &depImage)
	if err != nil || depStatus != "queued" || depTrigger != "manual" || depImage != image {
		t.Fatalf("deployment = %q %q %q, %v", depStatus, depTrigger, depImage, err)
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type = 'deploy' AND project_id IS NOT NULL`); n != 1 {
		t.Fatalf("deploy jobs = %d, want 1", n)
	}
	if len(e.gh.tokReqs) < 1 || e.gh.tokReqs[0] != "site" {
		t.Fatalf("token must be scoped to the repo name, got %v", e.gh.tokReqs)
	}
	lines := e.lines(t)
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "ghs_") || !strings.Contains(joined, "compiling with token [redacted]") {
		t.Fatalf("token leaked or log missing:\n%s", joined)
	}
	var msg string
	_ = e.pool.QueryRow(context.Background(), `SELECT commit_message FROM builds WHERE id = $1`, e.build).Scan(&msg)
	if msg != "hello world" {
		t.Fatalf("commit message = %q", msg)
	}
	entries, _ := os.ReadDir(e.h.d.Config.WorkDir)
	if len(entries) != 0 {
		t.Fatalf("work dir not cleaned: %v", entries)
	}
}

func TestBuildFailureIsHandled(t *testing.T) {
	e := setup(t, time.Minute, func(_ context.Context, p SolveParams) error {
		p.Sink.Write("step 3 failed")
		return errors.New("process \"/bin/sh -c make\" did not complete successfully: exit code: 2")
	})
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatalf("a failed build is a handled result, got %v", err)
	}
	status, _, image, errMsg, _ := e.row(t)
	if status != "failed" || image != "" || !strings.Contains(errMsg, "exit code: 2") {
		t.Fatalf("row = %s %q %q", status, image, errMsg)
	}
	if e.gh.states() != "pending,failure" {
		t.Fatalf("statuses = %s", e.gh.states())
	}
	// A failed build creates no deployment, so the old version keeps serving.
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM deployments`) + testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type = 'deploy'`); n != 0 {
		t.Fatalf("a failed build created %d deploy rows", n)
	}
}

func TestSuccessfulBuildOfADeletingAppDoesNotDeploy(t *testing.T) {
	e := setup(t, time.Minute, func(context.Context, SolveParams) error { return nil })
	if _, err := e.pool.Exec(context.Background(), `UPDATE apps SET status = 'deleting'`); err != nil {
		t.Fatal(err)
	}
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _, _ := e.row(t); status != "succeeded" {
		t.Fatalf("status = %s", status)
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM deployments`) + testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type = 'deploy'`); n != 0 {
		t.Fatalf("a deleting app got %d deploy rows", n)
	}
	if e.gh.states() != "pending" {
		t.Fatalf("statuses = %s, want only the build-start pending", e.gh.states())
	}
}

func TestBuildTimeout(t *testing.T) {
	e := setup(t, 300*time.Millisecond, func(ctx context.Context, p SolveParams) error {
		p.Sink.Write("working...")
		<-ctx.Done()
		return ctx.Err()
	})
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	status, _, _, errMsg, _ := e.row(t)
	if status != "timed_out" || !strings.HasPrefix(errMsg, "Build stopped after") {
		t.Fatalf("row = %s %q", status, errMsg)
	}
	lines := e.lines(t)
	if len(lines) == 0 || !strings.HasPrefix(lines[len(lines)-1], "Build stopped after") {
		t.Fatalf("last line = %v", lines)
	}
	if e.gh.states() != "pending,error" {
		t.Fatalf("statuses = %s", e.gh.states())
	}
}

func TestShutdownIsNotATimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	e := setup(t, time.Minute, func(c context.Context, p SolveParams) error {
		cancel()
		<-c.Done()
		return c.Err()
	})
	err := e.h.run(ctx, e.job)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled so the job is requeued", err)
	}
	if status, _, _, _, _ := e.row(t); status != "running" {
		t.Fatalf("status = %s: a shutdown must leave the build for the retry", status)
	}
	// The retry starts clean and succeeds.
	e.h.h.Solve = func(context.Context, SolveParams) error { return nil }
	if err := e.h.run(context.Background(), e.job); err != nil {
		t.Fatal(err)
	}
	if status, _, _, _, _ := e.row(t); status != "succeeded" {
		t.Fatalf("status = %s", status)
	}
	e.lines(t) // checks seq contiguity from 0 after the retry
}

func TestInfraErrorIsReturned(t *testing.T) {
	e := setup(t, time.Minute, func(context.Context, SolveParams) error {
		return fmt.Errorf("%w: connection refused", ErrBuildKitDown)
	})
	err := e.h.run(context.Background(), e.job)
	if !errors.Is(err, ErrBuildKitDown) {
		t.Fatalf("err = %v, want ErrBuildKitDown so the queue retries", err)
	}
	if status, _, _, _, _ := e.row(t); status != "running" {
		t.Fatalf("status = %s", status)
	}
}
