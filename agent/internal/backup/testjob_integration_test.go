//go:build integration

package backup

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The backup_test job end to end: the real queue worker (so the role check is the
// real one), the real database, a real S3 server and the real agent key code.

type jobEnv struct {
	pool  *pgxpool.Pool
	srv   *s3Server
	kp    *secrets.Keypair
	svc   *Service
	log   *bytes.Buffer
	recip string // an age recipient some tests need
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newJobEnv(t *testing.T) (*jobEnv, *syncBuf) {
	t.Helper()
	srv := startS3(t, testBucket)
	pool, _ := testdb.New(t)
	kp, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svcKeys := secrets.NewService(kp, nil, log)
	e := &jobEnv{pool: pool, srv: srv, kp: kp}
	e.svc = &Service{Q: db.New(pool), Open: svcKeys.OpenSealed, Log: log, RootCAs: srv.Roots, AllowPrivate: true}
	return e, logs
}

// target saves a backup target for a project, with the given secret (the real
// one by default), sealed to the agent's key. Returns the age private key.
func (e *jobEnv) target(t *testing.T, project uuid.UUID, secret string, bucket string) string {
	t.Helper()
	id := newKey(t)
	creds := fmt.Sprintf(`{"access_key_id":%q,"secret_access_key":%q}`, e.srv.AccessKey, secret)
	sealed, err := secrets.Seal(e.kp.Public(), []byte(creds))
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.pool.Exec(context.Background(), `
		INSERT INTO project_backup_targets (project_id, endpoint, bucket, prefix, sealed_credentials, key_id, age_recipient, recipient_fingerprint)
		VALUES ($1, $2, $3, 'modulo/', $4, $5, $6, $7)`,
		project, e.srv.Endpoint, bucket, sealed, e.kp.KeyID, id.Recipient().String(), Fingerprint(id.Recipient().String()))
	if err != nil {
		t.Fatal(err)
	}
	return id.String()
}

type result struct {
	TestedAt *time.Time
	OK       *bool
	Code     *string
	Rev      int
}

func (r result) String() string {
	ok, code := "nil", "nil"
	if r.OK != nil {
		ok = fmt.Sprint(*r.OK)
	}
	if r.Code != nil {
		code = *r.Code
	}
	return fmt.Sprintf("tested=%v ok=%s code=%s rev=%d", r.TestedAt, ok, code, r.Rev)
}

func (e *jobEnv) result(t *testing.T, project uuid.UUID) result {
	t.Helper()
	var r result
	if err := e.pool.QueryRow(context.Background(),
		`SELECT tested_at, test_ok, test_error_code, config_rev FROM project_backup_targets WHERE project_id = $1`, project).
		Scan(&r.TestedAt, &r.OK, &r.Code, &r.Rev); err != nil {
		t.Fatal(err)
	}
	return r
}

func (e *jobEnv) run(t *testing.T, h queue.Handlers) {
	t.Helper()
	w := queue.New(e.pool, slog.New(slog.DiscardHandler), h, queue.Options{
		AgentID: "test", Version: "test", MaxBuilds: 1,
		Poll: 25 * time.Millisecond, Heartbeat: 50 * time.Millisecond, Reap: time.Hour,
		StaleAfter: time.Minute, ShutdownGrace: 2 * time.Second,
		Backoff: queue.Backoff{Base: 10 * time.Millisecond, Cap: 20 * time.Millisecond},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = w.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
}

func waitJob(t *testing.T, pool *pgxpool.Pool, id int64, status string) testdb.JobRow {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if r := testdb.GetJob(t, pool, id); r.Status == status {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job %d never reached %s: %+v", id, status, testdb.GetJob(t, pool, id))
	return testdb.JobRow{}
}

func payload(p uuid.UUID) string { return fmt.Sprintf(`{"project_id":%q}`, p) }

func TestBackupTestJob(t *testing.T) {
	e, logs := newJobEnv(t)
	pa := testdb.Project(t, e.pool, "pa")
	pb := testdb.Project(t, e.pool, "pb")
	adminA := testdb.User(t, e.pool, false)
	devA := testdb.User(t, e.pool, false)
	viewerA := testdb.User(t, e.pool, false)
	adminB := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, pa, adminA, "admin")
	testdb.Member(t, e.pool, pa, devA, "developer")
	testdb.Member(t, e.pool, pa, viewerA, "viewer")
	testdb.Member(t, e.pool, pb, adminB, "admin")
	e.target(t, pa, e.srv.SecretKey, testBucket)
	e.target(t, pb, "the-wrong-secret-0123456789ABC", testBucket)

	ran := map[int64]bool{}
	var mu sync.Mutex
	e.run(t, queue.Handlers{"backup_test": func(ctx context.Context, j db.Job) error {
		mu.Lock()
		ran[j.ID] = true
		mu.Unlock()
		return e.svc.Test(ctx, j)
	}})

	t.Run("an admin's test passes and leaves nothing in the bucket", func(t *testing.T) {
		id := testdb.Job(t, e.pool, "backup_test", payload(pa), &pa, &adminA)
		waitJob(t, e.pool, id, "succeeded")
		r := e.result(t, pa)
		if r.TestedAt == nil || r.OK == nil || !*r.OK || r.Code != nil {
			t.Fatalf("result: %+v", r)
		}
		st := e.srv.store(t, testBucket)
		keys, err := st.List(context.Background(), "", 0)
		if err != nil || len(keys) != 0 {
			t.Fatalf("bucket not empty after the test: %v %v", keys, err)
		}
	})

	t.Run("repeating the job is harmless", func(t *testing.T) {
		for range 2 {
			id := testdb.Job(t, e.pool, "backup_test", payload(pa), &pa, &adminA)
			waitJob(t, e.pool, id, "succeeded")
		}
		if r := e.result(t, pa); r.OK == nil || !*r.OK {
			t.Fatalf("result: %+v", r)
		}
	})

	refused := func(t *testing.T, name string, project uuid.UUID, user uuid.UUID, pl string) {
		t.Helper()
		before := e.result(t, project)
		id := testdb.Job(t, e.pool, "backup_test", pl, &project, &user)
		r := waitJob(t, e.pool, id, "failed")
		mu.Lock()
		didRun := ran[id]
		mu.Unlock()
		if r.Error != "forbidden" || r.Attempts != 1 || didRun {
			t.Errorf("%s: job %+v, handler ran = %v", name, r, didRun)
		}
		if after := e.result(t, project); after.String() != before.String() {
			t.Errorf("%s: a refused job changed the target: %+v -> %+v", name, before, after)
		}
	}
	t.Run("below admin is refused", func(t *testing.T) {
		refused(t, "developer", pa, devA, payload(pa))
		refused(t, "viewer", pa, viewerA, payload(pa))
	})
	t.Run("an admin of another project is refused", func(t *testing.T) {
		refused(t, "admin of B on project A", pa, adminB, payload(pa))
	})
	t.Run("a payload for another project is not run", func(t *testing.T) {
		// adminB may test project B; the payload names A. The job must not touch A.
		before := e.result(t, pa)
		id := testdb.Job(t, e.pool, "backup_test", payload(pa), &pb, &adminB)
		r := waitJob(t, e.pool, id, "failed")
		if r.Attempts != 1 {
			t.Errorf("a mismatched payload must not be retried: %+v", r)
		}
		if after := e.result(t, pa); after.String() != before.String() {
			t.Errorf("project A's target changed: %+v -> %+v", before, after)
		}
	})

	t.Run("a wrong secret is recorded as auth_failed, without the secret", func(t *testing.T) {
		id := testdb.Job(t, e.pool, "backup_test", payload(pb), &pb, &adminB)
		waitJob(t, e.pool, id, "succeeded") // a failed test is a result, not a failed job
		r := e.result(t, pb)
		if r.OK == nil || *r.OK || r.Code == nil || *r.Code != contracts.BackupErrAuthFailed {
			t.Fatalf("result: %+v", r)
		}
	})

	t.Run("no secret in any log line", func(t *testing.T) {
		out := logs.String()
		for _, leak := range []string{e.srv.SecretKey, "the-wrong-secret", e.srv.AccessKey} {
			if strings.Contains(out, leak) {
				t.Errorf("the log holds %q", leak)
			}
		}
		if !strings.Contains(out, "backup test finished") {
			t.Error("the job logged nothing")
		}
	})
}

func TestBackupTestJobEdgeCases(t *testing.T) {
	e, _ := newJobEnv(t)
	ctx := context.Background()
	p := testdb.Project(t, e.pool, "px")
	admin := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, p, admin, "admin")

	job := func(project uuid.UUID) db.Job {
		return db.Job{ID: 1, Type: "backup_test", Payload: []byte(payload(project)), ProjectID: uuid.NullUUID{UUID: project, Valid: true}}
	}

	t.Run("no target: nothing is recorded and the job ends cleanly", func(t *testing.T) {
		if err := e.svc.Test(ctx, job(p)); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("a missing bucket is bucket_missing", func(t *testing.T) {
		e.target(t, p, e.srv.SecretKey, "test-no-such-bucket")
		if err := e.svc.Test(ctx, job(p)); err != nil {
			t.Fatal(err)
		}
		r := e.result(t, p)
		if r.OK == nil || *r.OK || r.Code == nil || *r.Code != contracts.BackupErrBucketMissing {
			t.Fatalf("result: %+v", r)
		}
	})

	t.Run("a result for an old revision is dropped", func(t *testing.T) {
		if _, err := e.pool.Exec(ctx, `UPDATE project_backup_targets SET bucket = $2, tested_at = NULL, test_ok = NULL, test_error_code = NULL WHERE project_id = $1`, p, testBucket); err != nil {
			t.Fatal(err)
		}
		// The settings change (revision bumped) after the test has loaded them.
		svc := *e.svc
		svc.Q = bumpingStore{TestStore: e.svc.Q, pool: e.pool, project: p}
		if err := svc.Test(ctx, job(p)); err != nil {
			t.Fatal(err)
		}
		r := e.result(t, p)
		if r.TestedAt != nil || r.OK != nil || r.Rev != 2 {
			t.Fatalf("a stale test result was stored: %+v", r)
		}
	})

	t.Run("an unreadable credentials blob is recorded, not retried", func(t *testing.T) {
		other, err := secrets.LoadOrCreate(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		sealed, _ := secrets.Seal(other.Public(), []byte(`{"access_key_id":"a","secret_access_key":"b"}`))
		if _, err := e.pool.Exec(ctx, `UPDATE project_backup_targets SET sealed_credentials = $2 WHERE project_id = $1`, p, sealed); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.Test(ctx, job(p)); err != nil {
			t.Fatal(err)
		}
		r := e.result(t, p)
		if r.OK == nil || *r.OK || r.Code == nil || *r.Code != contracts.BackupErrCredentialsUnreadable {
			t.Fatalf("result: %+v", r)
		}
	})

	t.Run("a bad payload is permanent", func(t *testing.T) {
		for _, pl := range []string{`{}`, `not json`, `{"project_id":"nope"}`} {
			j := job(p)
			j.Payload = []byte(pl)
			if err := e.svc.Test(ctx, j); err == nil || !queue.IsPermanent(err) {
				t.Errorf("payload %q: err = %v", pl, err)
			}
		}
	})
}

// bumpingStore changes the target's settings revision right after the test has
// read it, the way a save of new settings would while a slow test runs.
type bumpingStore struct {
	TestStore
	pool    *pgxpool.Pool
	project uuid.UUID
}

func (b bumpingStore) GetBackupTarget(ctx context.Context, id uuid.UUID) (db.GetBackupTargetRow, error) {
	row, err := b.TestStore.GetBackupTarget(ctx, id)
	if err == nil {
		_, err = b.pool.Exec(ctx, `UPDATE project_backup_targets SET config_rev = config_rev + 1 WHERE project_id = $1`, b.project)
	}
	return row, err
}
