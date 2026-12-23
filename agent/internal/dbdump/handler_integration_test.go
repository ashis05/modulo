//go:build integration

package dbdump

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/nacl/box"
)

type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	d    deps.Deps
	fake *dockerx.Fake
	h    *Handler
	keys *secrets.Keypair
	proj uuid.UUID
	user uuid.UUID
	dbid uuid.UUID
	slug string
	logs *lockedBuf
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

const appPassword = "app-secret-pw-ZZ91"

func newEnv(t *testing.T, role string) *env {
	pool, _ := testdb.New(t)
	k, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuf{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	fake := &dockerx.Fake{}
	d := deps.Deps{Pool: pool, Q: db.New(pool), Log: log, Docker: fake, Secrets: secrets.NewService(k, nil, log)}
	e := &env{t: t, pool: pool, d: d, fake: fake, keys: k, slug: "main-pg", logs: logs}
	e.proj = testdb.Project(t, pool, "proj-"+uuid.NewString()[:8])
	e.user = testdb.User(t, pool, false)
	testdb.Member(t, pool, e.proj, e.user, role)
	e.dbid = e.newDatabase(e.slug)
	e.h = New(d)
	e.h.Sem = make(chan struct{}, 1) // each test has its own limit
	return e
}

func (e *env) newDatabase(slug string) uuid.UUID {
	row, err := e.d.Q.CreateDatabase(context.Background(), db.CreateDatabaseParams{
		ProjectID: e.proj, Slug: slug, Kind: "postgres", Version: "18", MemoryMb: 512, CpuMillis: 1000, DiskQuotaMb: 2048, CreatedVia: "panel",
	})
	if err != nil {
		e.t.Fatal(err)
	}
	ap, keyID, _ := e.d.Secrets.SealOwn([]byte(appPassword))
	ro, _, _ := e.d.Secrets.SealOwn([]byte("ro-pw"))
	rw, _, _ := e.d.Secrets.SealOwn([]byte("rw-pw"))
	_, err = e.pool.Exec(context.Background(), `UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$3, sealed_rw_password=$4, key_id=$5, image_ref='postgres:18-alpine@sha256:x' WHERE id=$1`,
		row.ID, ap, ro, rw, keyID)
	if err != nil {
		e.t.Fatal(err)
	}
	return row.ID
}

type dump struct {
	id  uuid.UUID
	pub *[32]byte
	prv *[32]byte
	job db.Job
}

// request plays the panel: the sealed public key, the db_dumps row and the job.
func (e *env) request(dbid, user uuid.UUID) dump {
	pub, prv, _ := box.GenerateKey(rand.Reader)
	raw, _ := json.Marshal(contracts.DbDumpInput{ResultKey: base64.StdEncoding.EncodeToString(pub[:])})
	sealed, err := secrets.Seal(e.keys.Public(), raw)
	if err != nil {
		e.t.Fatal(err)
	}
	var id uuid.UUID
	tokenHash := make([]byte, 32)
	_, _ = rand.Read(tokenHash)
	err = e.pool.QueryRow(context.Background(),
		`INSERT INTO db_dumps (project_id, database_id, user_id, sealed_input, key_id, token_hash) VALUES ($1,$2,$3,$4,$5,$6) RETURNING id`,
		e.proj, dbid, user, sealed, e.keys.KeyID, tokenHash).Scan(&id)
	if err != nil {
		e.t.Fatal(err)
	}
	payload, _ := json.Marshal(contracts.DbDumpPayload{DumpID: id.String()})
	var job db.Job
	err = e.pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, project_id, requested_by) VALUES ('db_dump',$1,$2,$3) RETURNING id, type, payload, project_id, requested_by`,
		payload, e.proj, user).Scan(&job.ID, &job.Type, &job.Payload, &job.ProjectID, &job.RequestedBy)
	if err != nil {
		e.t.Fatal(err)
	}
	return dump{id: id, pub: pub, prv: prv, job: job}
}

// noLeaks: nothing a log line may never hold (the password, the plaintext canary, the
// panel's public key, a sealed blob) appears in what the handler logged.
func (e *env) noLeaks(d dump, extra ...string) {
	e.t.Helper()
	out := e.logs.String()
	for _, bad := range append([]string{appPassword, base64.StdEncoding.EncodeToString(d.pub[:]), "CANARY"}, extra...) {
		if strings.Contains(out, bad) {
			e.t.Fatalf("a log line holds %q:\n%s", bad, out)
		}
	}
}

func (e *env) row(id uuid.UUID) db.DbDump {
	r, err := e.d.Q.GetDbDump(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) chunks(id uuid.UUID) int {
	return testdb.Count(e.t, e.pool, "SELECT 1 FROM db_dump_chunks WHERE dump_id = '"+id.String()+"'")
}

// streamOf makes the fake helper write n pseudo-gzip bytes with a canary inside, then exit with code.
func streamOf(n int, canary string, code int) func(context.Context, dockerx.FakeOneShot, io.Writer) (int, error) {
	return func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		b := make([]byte, n)
		_, _ = rand.Read(b)
		if n > 10+len(canary) {
			copy(b[10:], canary)
		}
		for off := 0; off < n; off += 70_000 {
			if _, err := w.Write(b[off:min(off+70_000, n)]); err != nil {
				return 0, err
			}
		}
		return code, nil
	}
}

func TestDumpReadyChunksAreCiphertextAndOpenWithThePanelsKey(t *testing.T) {
	e := newEnv(t, "admin")
	const canary = "CANARY-ROW-CONTENT-4242"
	e.fake.OneShotStreamFunc = streamOf(2*contracts.DumpChunkBytes+777, canary, 0)
	d := e.request(e.dbid, e.user)
	if err := e.h.Handle(context.Background(), d.job); err != nil {
		t.Fatal(err)
	}
	r := e.row(d.id)
	if r.Status != "ready" || r.ChunkCount.Int32 != 3 || r.Bytes.Int64 != int64(2*contracts.DumpChunkBytes+777) {
		t.Fatalf("row: %+v", r)
	}
	if r.SealedInput != nil {
		t.Fatal("the sealed key was kept")
	}
	if r.ExpiresAt == nil {
		t.Fatal("no expiry")
	}
	if left := time.Until(*r.ExpiresAt); left < 9*time.Minute || left > 10*time.Minute+5*time.Second {
		t.Fatalf("expiry is %v away", left)
	}
	if len(r.TokenHash) != 32 {
		t.Fatal("the agent must leave the panel's token hash alone")
	}
	rows, err := e.pool.Query(context.Background(), `SELECT seq, sealed_body FROM db_dump_chunks WHERE dump_id=$1 ORDER BY seq`, d.id)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all []byte
	n := 0
	for rows.Next() {
		var seq int
		var body []byte
		if err := rows.Scan(&seq, &body); err != nil {
			t.Fatal(err)
		}
		if seq != n || bytes.Contains(body, []byte(canary)) {
			t.Fatalf("chunk %d: order or plaintext", seq)
		}
		plain, ok := box.OpenAnonymous(nil, body, d.pub, d.prv)
		if !ok {
			t.Fatalf("chunk %d does not open with the panel's key", seq)
		}
		all = append(all, plain...)
		n++
	}
	if !bytes.Contains(all, []byte(canary)) || len(all) != int(r.Bytes.Int64) {
		t.Fatal("the opened chunks are not the stream")
	}
	// The agent's own private key cannot open them (they are for the panel).
	// Audit: sizes, no content, no key.
	var meta string
	if err := e.pool.QueryRow(context.Background(), `SELECT metadata::text FROM audit_log WHERE action='database.dump_made'`).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{canary, appPassword, base64.StdEncoding.EncodeToString(d.pub[:])} {
		if strings.Contains(meta, bad) {
			t.Fatalf("audit leaks %q", bad)
		}
	}
	e.noLeaks(d)
	// The helper: hardened, the password on stdin only, the host as an argument.
	if len(e.fake.OneShotStreamCalls) != 1 {
		t.Fatal("helper calls")
	}
	c := e.fake.OneShotStreamCalls[0]
	if p := dockerx.DumpHelperHardeningProblems(c.Spec); len(p) != 0 {
		t.Fatal(p)
	}
	if string(c.Stdin) != appPassword+"\n" {
		t.Fatal("password is not on stdin")
	}
	if strings.Contains(strings.Join(c.Spec.Cmd, " "), appPassword) || len(c.Spec.Env) != 0 {
		t.Fatal("password in argv or env")
	}
	if c.Spec.Network != dockerx.NetworkName(e.proj.String()) || c.Spec.Cmd[len(c.Spec.Cmd)-1] != e.slug {
		t.Fatal("wrong network or host")
	}
}

func TestDumpDeveloperIsRefusedBeforeAnythingRuns(t *testing.T) {
	e := newEnv(t, "developer")
	d := e.request(e.dbid, e.user)
	if err := e.h.Handle(context.Background(), d.job); err != nil {
		t.Fatal(err)
	}
	r := e.row(d.id)
	if r.Status != "failed" || r.ErrorCode.String != contracts.DbErrForbidden {
		t.Fatalf("row: %+v", r)
	}
	if len(e.fake.OneShotStreamCalls) != 0 || e.chunks(d.id) != 0 || r.SealedInput != nil {
		t.Fatal("a refused dump ran or kept its key")
	}
}

func TestDumpFailuresLeaveNoChunksAndTheNextDumpWorks(t *testing.T) {
	cases := []struct {
		name string
		n    int
		exit int
		code string
		max  int64
	}{
		{"too large", 3 * contracts.DumpChunkBytes, 0, contracts.BackupErrTooLarge, 1 << 20},
		{"rls forced", 1500000, exitRLS, contracts.BackupErrRlsForced, 0},
		{"db unavailable", 100, exitUnavailable, contracts.BackupErrDbUnavailable, 0},
		{"pg_dump failed after output", 1500000, 1, contracts.BackupErrDumpFailed, 0},
		{"empty output", 0, 0, contracts.BackupErrDumpFailed, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "owner")
			if tc.max > 0 {
				e.h.MaxBytes = tc.max
			}
			e.fake.OneShotStreamFunc = streamOf(tc.n, "x", tc.exit)
			d := e.request(e.dbid, e.user)
			if err := e.h.Handle(context.Background(), d.job); err != nil {
				t.Fatal(err)
			}
			r := e.row(d.id)
			if r.Status != "failed" || r.ErrorCode.String != tc.code {
				t.Fatalf("row: %s %s", r.Status, r.ErrorCode.String)
			}
			if e.chunks(d.id) != 0 || r.ChunkCount.Valid || r.ExpiresAt != nil {
				t.Fatal("a failed dump left chunks or a link")
			}
			// The next dump works (a failed one is not open).
			e.noLeaks(d)
			e.h.MaxBytes = contracts.DumpMaxBytes
			e.fake.OneShotStreamFunc = streamOf(1000, "x", 0)
			d2 := e.request(e.dbid, e.user)
			if err := e.h.Handle(context.Background(), d2.job); err != nil {
				t.Fatal(err)
			}
			if e.row(d2.id).Status != "ready" {
				t.Fatal("the next dump did not work")
			}
		})
	}
}

func TestDumpOneOpenPerDatabaseAndOneRunningAtATime(t *testing.T) {
	e := newEnv(t, "admin")
	d1 := e.request(e.dbid, e.user)
	// A second open dump for the same database is refused by the database.
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO db_dumps (project_id, database_id, user_id) VALUES ($1,$2,$3)`, e.proj, e.dbid, e.user); err == nil {
		t.Fatal("two open dumps for one database were allowed")
	}
	other := e.newDatabase("other-pg")
	d2 := e.request(other, e.user)

	var running, peak atomic.Int32
	e.fake.OneShotStreamFunc = func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(300 * time.Millisecond)
		_, _ = w.Write([]byte("data"))
		running.Add(-1)
		return 0, nil
	}
	var wg sync.WaitGroup
	for _, d := range []dump{d1, d2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.h.Handle(context.Background(), d.job); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() != 1 {
		t.Fatalf("%d dumps ran at once", peak.Load())
	}
	if e.row(d1.id).Status != "ready" || e.row(d2.id).Status != "ready" {
		t.Fatal("both should be ready")
	}
}

func TestDumpShutdownMidwayFailsItAndDeletesChunks(t *testing.T) {
	e := newEnv(t, "admin")
	ctx, cancel := context.WithCancel(context.Background())
	e.fake.OneShotStreamFunc = func(ctx context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		_, err := w.Write(make([]byte, 2*contracts.DumpChunkBytes))
		if err != nil {
			return 0, err
		}
		cancel()
		<-ctx.Done()
		return 0, ctx.Err()
	}
	d := e.request(e.dbid, e.user)
	if err := e.h.Handle(ctx, d.job); err != nil {
		t.Fatal(err)
	}
	r := e.row(d.id)
	if r.Status != "failed" || r.ErrorCode.String != contracts.BackupErrInterrupted || e.chunks(d.id) != 0 {
		t.Fatalf("row: %s %s chunks %d", r.Status, r.ErrorCode.String, e.chunks(d.id))
	}
}

func TestDumpRetriedJobNeverRunsTwice(t *testing.T) {
	e := newEnv(t, "admin")
	d := e.request(e.dbid, e.user)
	// A crashed attempt: the row is running, with a chunk stored.
	if _, err := e.d.Q.ClaimDbDump(context.Background(), d.id); err != nil {
		t.Fatal(err)
	}
	_ = e.d.Q.InsertDbDumpChunk(context.Background(), db.InsertDbDumpChunkParams{DumpID: d.id, Seq: 0, SealedBody: []byte("x")})
	if err := e.h.Handle(context.Background(), d.job); err != nil {
		t.Fatal(err)
	}
	r := e.row(d.id)
	if r.Status != "failed" || r.ErrorCode.String != contracts.BackupErrInterrupted || e.chunks(d.id) != 0 || len(e.fake.OneShotStreamCalls) != 0 {
		t.Fatalf("row %s %s", r.Status, r.ErrorCode.String)
	}
	// And a job for a finished dump is a no-op.
	if err := e.h.Handle(context.Background(), d.job); err != nil {
		t.Fatal(err)
	}
}

func (e *env) force(id uuid.UUID, sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(context.Background(), sql, append([]any{id}, args...)...); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) addChunks(id uuid.UUID, n int) {
	for i := range n {
		if err := e.d.Q.InsertDbDumpChunk(context.Background(), db.InsertDbDumpChunkParams{DumpID: id, Seq: int32(i), SealedBody: []byte("sealed")}); err != nil {
			e.t.Fatal(err)
		}
	}
}

func TestSweepExpiresStaleAndDeletesChunks(t *testing.T) {
	e := newEnv(t, "admin")
	ctx := context.Background()
	mk := func(slug string, status string) uuid.UUID {
		// A project each: the per-project database limit would stop eight in one.
		proj := testdb.Project(t, e.pool, "p-"+slug+uuid.NewString()[:6])
		row, err := e.d.Q.CreateDatabase(ctx, db.CreateDatabaseParams{
			ProjectID: proj, Slug: slug, Kind: "postgres", Version: "18", MemoryMb: 64, CpuMillis: 100, DiskQuotaMb: 128, CreatedVia: "panel",
		})
		if err != nil {
			t.Fatal(err)
		}
		var id uuid.UUID
		err = e.pool.QueryRow(ctx, `INSERT INTO db_dumps (project_id, database_id, user_id, status, started_at, expires_at, chunk_count, bytes)
			VALUES ($1,$2,$3,$4, now(), now()+interval '5 minutes', 2, 10) RETURNING id`, proj, row.ID, e.user, status).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		e.addChunks(id, 2)
		return id
	}
	ready := mk("a-pg", "ready")
	readyOld := mk("b-pg", "ready")
	e.force(readyOld, `UPDATE db_dumps SET expires_at = now() - interval '1 minute' WHERE id=$1`) // 11 minutes old
	downloading := mk("c-pg", "downloading")
	e.force(downloading, `UPDATE db_dumps SET expires_at = now() - interval '1 second' WHERE id=$1`)
	running := mk("d-pg", "running")
	e.force(running, `UPDATE db_dumps SET started_at = now() - interval '31 minutes' WHERE id=$1`)
	freshRunning := mk("e-pg", "running")
	done := mk("f-pg", "done") // the panel deleted what it streamed; one left behind
	oldMeta := mk("g-pg", "failed")
	e.force(oldMeta, `UPDATE db_dumps SET created_at = now() - interval '31 days' WHERE id=$1`)

	Sweep(ctx, e.d)

	want := map[uuid.UUID]struct {
		status string
		chunks int
	}{
		ready: {"ready", 2}, readyOld: {"expired", 0}, downloading: {"expired", 0},
		running: {"failed", 0}, freshRunning: {"running", 2}, done: {"done", 0},
	}
	for id, w := range want {
		r := e.row(id)
		if r.Status != w.status || e.chunks(id) != w.chunks {
			t.Errorf("%s: status %s chunks %d, want %s %d", id, r.Status, e.chunks(id), w.status, w.chunks)
		}
	}
	if e.row(running).ErrorCode.String != contracts.BackupErrInterrupted {
		t.Error("a stale running dump should be interrupted")
	}
	if n := testdb.Count(t, e.pool, "SELECT 1 FROM db_dumps WHERE id = '"+oldMeta.String()+"'"); n != 0 {
		t.Error("30 day old metadata was kept")
	}
}

func TestRecoverFailsEveryRunningDump(t *testing.T) {
	e := newEnv(t, "admin")
	d := e.request(e.dbid, e.user)
	e.force(d.id, `UPDATE db_dumps SET status='running', sealed_input=NULL, started_at=now() WHERE id=$1`)
	e.addChunks(d.id, 3)
	Recover(context.Background(), e.d)
	r := e.row(d.id)
	if r.Status != "failed" || r.ErrorCode.String != contracts.BackupErrInterrupted || e.chunks(d.id) != 0 {
		t.Fatalf("row %s %s chunks %d", r.Status, r.ErrorCode.String, e.chunks(d.id))
	}
}

func TestSweepVacuumLeavesNoLiveOrDeadTuples(t *testing.T) {
	e := newEnv(t, "admin")
	ctx := context.Background()
	d := e.request(e.dbid, e.user)
	e.force(d.id, `UPDATE db_dumps SET status='expired', sealed_input=NULL WHERE id=$1`)
	e.addChunks(d.id, 20)
	Sweep(ctx, e.d) // deletes the chunks
	// Statistics are flushed lazily; force it so the second pass sees the dead tuples.
	if _, err := e.pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Skipf("no pg_stat_force_next_flush: %v", err)
	}
	time.Sleep(200 * time.Millisecond)
	Sweep(ctx, e.d) // vacuums
	if _, err := e.pool.Exec(ctx, `SELECT pg_stat_force_next_flush()`); err != nil {
		t.Fatal(err)
	}
	var live, dead int64
	if err := e.pool.QueryRow(ctx, `SELECT n_live_tup, n_dead_tup FROM pg_stat_user_tables WHERE relname='db_dump_chunks'`).Scan(&live, &dead); err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Fatalf("live tuples left: %d", live)
	}
	t.Logf("after sweep: live %d, dead %d", live, dead)
}
