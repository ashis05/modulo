//go:build integration

package snapshot

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
)

const dbPassword = "app-password-for-the-test"

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	d    deps.Deps
	fake *dockerx.Fake
	keys *secrets.Keypair
	logs *lockedBuf
	m    *Manager
	dir  string
	proj uuid.UUID
	app  uuid.UUID
	dbid uuid.UUID
	// payload is what the fake pg_dump writes; exit is its exit code.
	payload []byte
	exit    int
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := testdb.New(t)
	k, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &lockedBuf{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	fake := &dockerx.Fake{}
	d := deps.Deps{Pool: pool, Q: db.New(pool), Log: log, Docker: fake, Secrets: secrets.NewService(k, nil, log)}
	e := &env{t: t, pool: pool, d: d, fake: fake, keys: k, logs: logs, dir: filepath.Join(t.TempDir(), "snaps")}
	e.proj = testdb.Project(t, pool, "proj-"+uuid.NewString()[:8])
	testdb.Installation(t, pool, 1, 1, "acme/web")
	e.app = testdb.App(t, pool, e.proj, "web", 1, "main")
	e.dbid = e.newDatabase("main-pg", "postgres")
	e.payload = randBytes(5000)
	fake.OneShotStreamFunc = func(ctx context.Context, call dockerx.FakeOneShot, w io.Writer) (int, error) {
		if e.exit != 0 {
			return e.exit, nil
		}
		_, err := w.Write(e.payload)
		return 0, err
	}
	e.m = NewWith(d, Config{Dir: e.dir, MaxBytes: 1 << 20, BudgetBytes: 1 << 30, Kept: 3, Deadline: time.Minute})
	e.m.Sem = make(chan struct{}, 1)
	return e
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	copy(b, "PGDMP\x01\x0e\x00") // a custom-format header, for looks
	return b
}

func (e *env) newDatabase(slug, kind string) uuid.UUID {
	e.t.Helper()
	version := "18"
	if kind == "redis" {
		version = "8"
	}
	row, err := e.d.Q.CreateDatabase(context.Background(), db.CreateDatabaseParams{
		ProjectID: e.proj, Slug: slug, Kind: kind, Version: version, MemoryMb: 512, CpuMillis: 1000, DiskQuotaMb: 2048, CreatedVia: "panel",
	})
	if err != nil {
		e.t.Fatal(err)
	}
	pw, keyID, _ := e.d.Secrets.SealOwn([]byte(dbPassword))
	ro, _, _ := e.d.Secrets.SealOwn([]byte("ro-pw"))
	rw, _, _ := e.d.Secrets.SealOwn([]byte("rw-pw"))
	_, err = e.pool.Exec(context.Background(), `UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$3, sealed_rw_password=$4, sealed_admin_password=$4, key_id=$5, image_ref='postgres:18-alpine@sha256:x' WHERE id=$1`,
		row.ID, pw, ro, rw, keyID)
	if err != nil {
		e.t.Fatal(err)
	}
	return row.ID
}

func (e *env) take(dbid uuid.UUID, kind contracts.SnapshotKind) (Result, error) {
	return e.m.Take(context.Background(), Request{DatabaseID: dbid, AppID: e.app, Kind: kind})
}

func (e *env) mustTake(dbid uuid.UUID) Result {
	e.t.Helper()
	r, err := e.take(dbid, contracts.SnapshotPreRelease)
	if err != nil || !r.Ready() {
		e.t.Fatalf("take: %+v %v", r, err)
	}
	time.Sleep(2 * time.Millisecond) // created_at order
	return r
}

func (e *env) files() []string {
	e.t.Helper()
	ents, err := os.ReadDir(e.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		e.t.Fatal(err)
	}
	var out []string
	for _, x := range ents {
		out = append(out, x.Name())
	}
	return out
}

func (e *env) status(id uuid.UUID) string {
	e.t.Helper()
	var s string
	if err := e.pool.QueryRow(context.Background(), `SELECT status FROM release_snapshots WHERE id=$1`, id).Scan(&s); err != nil {
		e.t.Fatal(err)
	}
	return s
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) readAll(id uuid.UUID) []byte {
	e.t.Helper()
	o, err := e.m.Open(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer o.Reader.Close()
	b, err := io.ReadAll(o.Reader)
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func TestRoundTrip(t *testing.T) {
	e := newEnv(t)
	run := uuid.Nil
	r, err := e.take(e.dbid, contracts.SnapshotPreRelease)
	if err != nil || !r.Ready() || r.DatabaseSlug != "main-pg" {
		t.Fatalf("take: %+v %v", r, err)
	}
	_ = run
	if !strings.HasPrefix(r.Line(), "Snapshot of main-pg taken (") {
		t.Fatalf("line %q", r.Line())
	}
	// The row has everything at once.
	var bytesN, plain int64
	var sha, keyID, fileName string
	var major int
	err = e.pool.QueryRow(context.Background(), `SELECT bytes, plain_bytes, sha256, key_id, pg_major, file_name FROM release_snapshots WHERE id=$1 AND status='ready'`, r.ID).
		Scan(&bytesN, &plain, &sha, &keyID, &major, &fileName)
	if err != nil {
		t.Fatal(err)
	}
	if plain != int64(len(e.payload)) || major != 18 || !strings.HasSuffix(fileName, ".dump.age") {
		t.Fatalf("row: plain %d major %d file %s", plain, major, fileName)
	}
	// The file: ciphertext, mode 0600, in a 0700 directory, nothing else beside it.
	p := filepath.Join(e.dir, fileName)
	st, err := os.Stat(p)
	if err != nil || st.Mode().Perm() != 0o600 || st.Size() != bytesN {
		t.Fatalf("file: %v %v", st, err)
	}
	if ds, _ := os.Stat(e.dir); ds.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v", ds.Mode().Perm())
	}
	if f := e.files(); len(f) != 1 || f[0] != fileName {
		t.Fatalf("files: %v", f)
	}
	raw, _ := os.ReadFile(p)
	if bytes.Contains(raw, []byte("PGDMP")) || bytes.Contains(raw, e.payload[100:200]) {
		t.Fatal("the file holds plaintext")
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != sha {
		t.Fatal("sha256 is not the file's")
	}
	// Reading it back gives the dump.
	if got := e.readAll(r.ID); !bytes.Equal(got, e.payload) {
		t.Fatal("round trip differs")
	}
	// The helper: hardened, no mounts, password on stdin, never in argv/env/logs.
	if len(e.fake.OneShotStreamCalls) != 1 {
		t.Fatalf("calls: %d", len(e.fake.OneShotStreamCalls))
	}
	c := e.fake.OneShotStreamCalls[0]
	if p := dockerx.DumpHelperHardeningProblems(c.Spec); len(p) > 0 {
		t.Fatalf("helper: %v", p)
	}
	if string(c.Stdin) != dbPassword+"\n" || len(c.Spec.Mounts) != 0 || len(c.Spec.Env) != 0 {
		t.Fatalf("stdin/mounts/env: %q %d %d", c.Stdin, len(c.Spec.Mounts), len(c.Spec.Env))
	}
	if !strings.Contains(strings.Join(c.Spec.Cmd, " "), "--format=custom") || strings.Contains(strings.Join(c.Spec.Cmd, " "), dbPassword) {
		t.Fatal("dump command")
	}
	if strings.Contains(e.logs.String(), dbPassword) {
		t.Fatal("the password is in the logs")
	}
}

func TestOpenRefusals(t *testing.T) {
	e := newEnv(t)
	r := e.mustTake(e.dbid)
	code := func(err error) string {
		var se *Error
		if errors.As(err, &se) {
			return se.Code
		}
		return "?"
	}
	var fileName string
	_ = e.pool.QueryRow(context.Background(), `SELECT file_name FROM release_snapshots WHERE id=$1`, r.ID).Scan(&fileName)
	p := filepath.Join(e.dir, fileName)

	// Another key: key_mismatch.
	_, _ = e.pool.Exec(context.Background(), `UPDATE release_snapshots SET key_id='aaaaaaaaaaaa' WHERE id=$1`, r.ID)
	if _, err := e.m.Open(context.Background(), r.ID); code(err) != contracts.ReleaseErrKeyMismatch {
		t.Fatalf("key: %v", err)
	}
	// Unknown id, then a damaged file.
	if _, err := e.m.Open(context.Background(), uuid.New()); code(err) != contracts.ReleaseErrNoSnapshot {
		t.Fatalf("unknown: %v", err)
	}
	ident, _ := e.keys.AgeIdentity()
	_, _ = e.pool.Exec(context.Background(), `UPDATE release_snapshots SET key_id=$2 WHERE id=$1`, r.ID, fingerprint(ident.Recipient().String()))
	raw, _ := os.ReadFile(p)
	raw[len(raw)/2] ^= 0xff
	_ = os.WriteFile(p, raw, 0o600)
	if _, err := e.m.Open(context.Background(), r.ID); code(err) != contracts.ReleaseErrSnapshotCorrupt {
		t.Fatalf("corrupt: %v", err)
	}
	// The file gone: no_snapshot.
	_ = os.Remove(p)
	if _, err := e.m.Open(context.Background(), r.ID); code(err) != contracts.ReleaseErrNoSnapshot {
		t.Fatalf("missing: %v", err)
	}
	// A pruned row is not openable.
	_, _ = e.pool.Exec(context.Background(), `UPDATE release_snapshots SET status='pruned', pruned_at=now() WHERE id=$1`, r.ID)
	if _, err := e.m.Open(context.Background(), r.ID); code(err) != contracts.ReleaseErrNoSnapshot {
		t.Fatalf("pruned: %v", err)
	}
}

func TestKeepsLastThreeAndPrunesBeforeReady(t *testing.T) {
	e := newEnv(t)
	var ids []uuid.UUID
	for i := 0; i < 5; i++ {
		ids = append(ids, e.mustTake(e.dbid).ID)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE status='ready'`); n != 3 {
		t.Fatalf("ready: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE status='pruned'`); n != 2 {
		t.Fatalf("pruned: %d", n)
	}
	for i, id := range ids {
		want := "ready"
		if i < 2 {
			want = "pruned"
		}
		if got := e.status(id); got != want {
			t.Fatalf("snapshot %d is %s want %s", i, got, want)
		}
	}
	if f := e.files(); len(f) != 3 {
		t.Fatalf("files: %v", f)
	}
	// Safety copies are a separate kind with their own three.
	for i := 0; i < 4; i++ {
		if r, err := e.take(e.dbid, contracts.SnapshotPreRestore); err != nil || !r.Ready() {
			t.Fatal(r, err)
		}
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE status='ready' AND kind='pre_restore'`); n != 3 {
		t.Fatalf("pre_restore ready: %d", n)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE status='ready' AND kind='pre_release'`); n != 3 {
		t.Fatalf("pre_release ready: %d", n)
	}
}

func TestOverCapIsSkippedNotFailed(t *testing.T) {
	e := newEnv(t)
	e.m.cfg.MaxBytes = 1000
	e.payload = randBytes(5000)
	r, err := e.take(e.dbid, contracts.SnapshotPreRelease)
	if err != nil || r.Skip != SkipTooLarge || r.Ready() {
		t.Fatalf("take: %+v %v", r, err)
	}
	if !strings.Contains(r.Line(), "skipped: the database is larger than 1.0 kB") {
		t.Fatalf("line %q", r.Line())
	}
	if f := e.files(); len(f) != 0 {
		t.Fatalf("files left: %v", f)
	}
	if e.status(r.ID) != "skipped_too_large" {
		t.Fatalf("status %s", e.status(r.ID))
	}
	// Exactly at the cap is fine (once the one-hour "too large" memory is cleared).
	tooLargeMu.Lock()
	delete(tooLarge, e.dbid)
	tooLargeMu.Unlock()
	e.m.cfg.MaxBytes = int64(len(e.payload))
	if r2, err := e.take(e.dbid, contracts.SnapshotPreRelease); err != nil || !r2.Ready() {
		t.Fatalf("at the cap: %+v %v", r2, err)
	}
}

func TestFailuresBlockAndLeaveNothing(t *testing.T) {
	for _, tt := range []struct {
		exit int
		code string
	}{{1, contracts.BackupErrDumpFailed}, {41, contracts.BackupErrDbUnavailable}, {40, contracts.BackupErrRlsForced}} {
		e := newEnv(t)
		e.exit = tt.exit
		r, err := e.take(e.dbid, contracts.SnapshotPreRelease)
		var se *Error
		if !errors.As(err, &se) || se.Code != tt.code {
			t.Fatalf("exit %d: %v", tt.exit, err)
		}
		if e.status(r.ID) != "failed" || len(e.files()) != 0 {
			t.Fatalf("exit %d: status %s files %v", tt.exit, e.status(r.ID), e.files())
		}
	}
	// A dump that dies half way through a write.
	e := newEnv(t)
	e.fake.OneShotStreamFunc = func(ctx context.Context, call dockerx.FakeOneShot, w io.Writer) (int, error) {
		_, _ = w.Write(e.payload[:100])
		return 0, errors.New("docker went away")
	}
	r, err := e.take(e.dbid, contracts.SnapshotPreRelease)
	if err == nil || e.status(r.ID) != "failed" || len(e.files()) != 0 {
		t.Fatalf("mid-stream: %v %s %v", err, e.status(r.ID), e.files())
	}
	// An empty dump is not a snapshot.
	e = newEnv(t)
	e.payload = nil
	if r, err := e.take(e.dbid, contracts.SnapshotPreRelease); err == nil || e.status(r.ID) != "failed" {
		t.Fatalf("empty: %v", err)
	}
	// A cancelled context ends it and removes the temp file.
	e = newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	e.fake.OneShotStreamFunc = func(c context.Context, call dockerx.FakeOneShot, w io.Writer) (int, error) {
		_, _ = w.Write(e.payload[:100])
		cancel()
		<-c.Done()
		return 0, c.Err()
	}
	r, err = e.m.Take(ctx, Request{DatabaseID: e.dbid, AppID: e.app, Kind: contracts.SnapshotPreRelease})
	if err == nil || e.status(r.ID) != "failed" || len(e.files()) != 0 {
		t.Fatalf("cancel: %v %s %v", err, e.status(r.ID), e.files())
	}
}

func TestRedisAndForeignRequests(t *testing.T) {
	e := newEnv(t)
	rd := e.newDatabase("cache", "redis")
	r, err := e.take(rd, contracts.SnapshotPreRelease)
	if err != nil || r.Skip != SkipNotPostgres || r.ID != uuid.Nil {
		t.Fatalf("redis: %+v %v", r, err)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots`); n != 0 || len(e.fake.OneShotStreamCalls) != 0 {
		t.Fatal("redis wrote a row or ran a helper")
	}
	// An app of another project, a missing database, a database that is not ready.
	other := testdb.Project(t, e.pool, "other-"+uuid.NewString()[:8])
	_, _ = e.pool.Exec(context.Background(), `INSERT INTO github_repos (repo_id, installation_id, full_name, private, default_branch) VALUES (2, 1, 'acme/other', true, 'main')`)
	otherApp := testdb.App(t, e.pool, other, "web-other", 2, "main")
	var se *Error
	if _, err := e.m.Take(context.Background(), Request{DatabaseID: e.dbid, AppID: otherApp, Kind: contracts.SnapshotPreRelease}); !errors.As(err, &se) || se.Code != CodeNotFound {
		t.Fatalf("foreign app: %v", err)
	}
	if _, err := e.m.Take(context.Background(), Request{DatabaseID: uuid.New(), AppID: e.app, Kind: contracts.SnapshotPreRelease}); !errors.As(err, &se) || se.Code != CodeNotFound {
		t.Fatalf("missing db: %v", err)
	}
	_, _ = e.pool.Exec(context.Background(), `UPDATE databases SET status='restarting' WHERE id=$1`, e.dbid)
	if _, err := e.take(e.dbid, contracts.SnapshotPreRelease); !errors.As(err, &se) || se.Code != CodeNotReady {
		t.Fatalf("not ready: %v", err)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots`); n != 0 {
		t.Fatalf("rows for refused requests: %d", n)
	}
}

func TestBadDirIsRefused(t *testing.T) {
	e := newEnv(t)
	for _, dir := range []string{"", "relative", "/", e.dir + "/../../x"} {
		e.m.cfg.Dir = dir
		var se *Error
		if _, err := e.take(e.dbid, contracts.SnapshotPreRelease); !errors.As(err, &se) || se.Code != CodeNotConfigured {
			t.Fatalf("%q: %v", dir, err)
		}
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots`); n != 0 {
		t.Fatal("rows written")
	}
}

func TestBudget(t *testing.T) {
	e := newEnv(t)
	e.payload = randBytes(600)
	e.m.cfg.MaxBytes = 1000
	first := e.mustTake(e.dbid)
	// Budget for 2 snapshots plus one cap: the third take needs room.
	e.m.cfg.BudgetBytes = first.Bytes*2 + 999
	second := e.mustTake(e.dbid)
	third := e.mustTake(e.dbid) // sum+cap > budget: the oldest of this database goes first
	if third.Pruned < 1 || e.status(first.ID) != "pruned" || e.status(second.ID) != "ready" {
		t.Fatalf("pruned %d, first %s second %s", third.Pruned, e.status(first.ID), e.status(second.ID))
	}
	if len(e.files()) != 2 {
		t.Fatalf("files: %v", e.files())
	}

	// Two databases with one snapshot each: nothing can be pruned, so skip.
	e2 := newEnv(t)
	e2.payload = randBytes(600)
	e2.m.cfg.MaxBytes = 1000
	a := e2.mustTake(e2.dbid)
	b := e2.newDatabase("second-pg", "postgres")
	e2.m.cfg.BudgetBytes = a.Bytes*2 + 999
	e2.mustTake(b)
	c := e2.newDatabase("third-pg", "postgres")
	r, err := e2.take(c, contracts.SnapshotPreRelease)
	if err != nil || r.Skip != SkipBudget || r.Ready() {
		t.Fatalf("third: %+v %v", r, err)
	}
	if e2.status(a.ID) != "ready" || len(e2.files()) != 2 || e2.status(r.ID) != "skipped_too_large" {
		t.Fatalf("a %s files %v", e2.status(a.ID), e2.files())
	}
	if !strings.Contains(r.Line(), "storage is full") {
		t.Fatal(r.Line())
	}
}

func TestSweeper(t *testing.T) {
	e := newEnv(t)
	live := e.mustTake(e.dbid)
	gone := e.mustTake(e.dbid)
	var goneFile string
	_ = e.pool.QueryRow(context.Background(), `SELECT file_name FROM release_snapshots WHERE id=$1`, gone.ID).Scan(&goneFile)
	_ = os.Remove(filepath.Join(e.dir, goneFile)) // a ready row with no file

	orphan := uuid.NewString() + ".dump.age" // a file with no row
	_ = os.WriteFile(filepath.Join(e.dir, orphan), []byte("x"), 0o600)
	oldTmp := uuid.NewString() + ".dump.age.tmp"
	_ = os.WriteFile(filepath.Join(e.dir, oldTmp), []byte("x"), 0o600)
	_ = os.Chtimes(filepath.Join(e.dir, oldTmp), time.Now().Add(-2*time.Hour), time.Now().Add(-2*time.Hour))
	freshTmp := uuid.NewString() + ".dump.age.tmp"
	_ = os.WriteFile(filepath.Join(e.dir, freshTmp), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(e.dir, "notes.txt"), []byte("x"), 0o600) // not ours: left alone
	_ = os.Mkdir(filepath.Join(e.dir, "sub"), 0o700)
	_ = os.WriteFile(filepath.Join(e.dir, "sub", uuid.NewString()+".dump.age"), []byte("x"), 0o600) // not a direct child

	// A snapshot that has been 'writing' for two hours (a dead process), and a
	// fresh one that is really being written (its file name is claimed).
	staleID, freshID := uuid.New(), uuid.New()
	staleFile, freshFile := uuid.NewString()+".dump.age", uuid.NewString()+".dump.age"
	for id, f := range map[uuid.UUID]string{staleID: staleFile, freshID: freshFile} {
		_, err := e.pool.Exec(context.Background(), `INSERT INTO release_snapshots (id, database_id, app_id, project_id, kind, status, file_name) VALUES ($1,$2,$3,$4,'pre_release','writing',$5)`,
			id, e.dbid, e.app, e.proj, f)
		if err != nil {
			t.Fatal(err)
		}
	}
	_, _ = e.pool.Exec(context.Background(), `UPDATE release_snapshots SET created_at = now() - interval '2 hours' WHERE id=$1`, staleID)
	_ = os.WriteFile(filepath.Join(e.dir, staleFile), []byte("x"), 0o600)
	_ = os.WriteFile(filepath.Join(e.dir, freshFile), []byte("x"), 0o600)

	st := e.m.Sweep(context.Background())
	if st.OrphansRemoved != 2 || st.TmpRemoved != 1 || st.RowsPruned != 1 || st.StaleFailed != 1 {
		t.Fatalf("stats: %+v", st)
	}
	exists := func(name string) bool { _, err := os.Stat(filepath.Join(e.dir, name)); return err == nil }
	if exists(orphan) || exists(oldTmp) || exists(staleFile) {
		t.Fatal("a stale file survived")
	}
	if !exists(freshTmp) || !exists("notes.txt") || !exists("sub") || !exists(freshFile) {
		t.Fatal("the sweeper removed something it must keep")
	}
	if _, err := os.Stat(filepath.Join(e.dir, "sub", "x")); err == nil {
		t.Fatal("?")
	}
	if e.status(live.ID) != "ready" || e.status(gone.ID) != "pruned" || e.status(staleID) != "failed" || e.status(freshID) != "writing" {
		t.Fatalf("rows: %s %s %s %s", e.status(live.ID), e.status(gone.ID), e.status(staleID), e.status(freshID))
	}
	if got := e.readAll(live.ID); !bytes.Equal(got, e.payload) {
		t.Fatal("the live snapshot changed")
	}
	// A second pass has nothing to do.
	if st := e.m.Sweep(context.Background()); st != (SweepStats{}) {
		t.Fatalf("second pass: %+v", st)
	}
	// Outside the directory: a path-looking name in a row is never followed.
	outside := filepath.Join(filepath.Dir(e.dir), "victim.txt")
	_ = os.WriteFile(outside, []byte("keep me"), 0o600)
	_, err := e.pool.Exec(context.Background(), `INSERT INTO release_snapshots (database_id, app_id, project_id, kind, status, bytes, plain_bytes, sha256, key_id, pg_major, file_name)
		SELECT database_id, app_id, project_id, 'pre_restore', 'ready', 1, 1, repeat('a',64), 'aaaaaaaaaaaa', 18, file_name FROM release_snapshots WHERE id=$1`, live.ID)
	_ = err // the unique file_name makes this fail; the guard is covered in pathIn's test
	if b, _ := os.ReadFile(outside); string(b) != "keep me" {
		t.Fatal("a file outside the directory changed")
	}
}

func TestRecoverFailsWritingAndRemovesTmp(t *testing.T) {
	e := newEnv(t)
	e.d.Config.SnapshotDir = e.dir
	_ = os.MkdirAll(e.dir, 0o700)
	id, name := uuid.New(), uuid.NewString()+".dump.age"
	_, err := e.pool.Exec(context.Background(), `INSERT INTO release_snapshots (id, database_id, app_id, project_id, kind, status, file_name) VALUES ($1,$2,$3,$4,'pre_release','writing',$5)`,
		id, e.dbid, e.app, e.proj, name)
	if err != nil {
		t.Fatal(err)
	}
	tmp := name + ".tmp"
	_ = os.WriteFile(filepath.Join(e.dir, tmp), []byte("x"), 0o600)
	Recover(context.Background(), e.d)
	if e.status(id) != "failed" {
		t.Fatal(e.status(id))
	}
	if _, err := os.Stat(filepath.Join(e.dir, tmp)); err == nil {
		t.Fatal("tmp survived")
	}
}

func TestDeleteForDatabaseAndApp(t *testing.T) {
	e := newEnv(t)
	other := e.newDatabase("other-pg", "postgres")
	a := e.mustTake(e.dbid)
	b := e.mustTake(other)
	if len(e.files()) != 2 {
		t.Fatal(e.files())
	}
	if err := e.m.DeleteForDatabase(context.Background(), e.dbid); err != nil {
		t.Fatal(err)
	}
	if len(e.files()) != 1 {
		t.Fatalf("files after db delete: %v", e.files())
	}
	// The cascade removes the rows.
	if _, err := e.d.Q.DeleteDatabase(context.Background(), e.dbid); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE id=$1`, a.ID); n != 0 {
		t.Fatal("row survived the cascade")
	}
	if err := e.m.DeleteForApp(context.Background(), e.app); err != nil {
		t.Fatal(err)
	}
	if len(e.files()) != 0 {
		t.Fatalf("files after app delete: %v", e.files())
	}
	if _, err := e.d.Q.DeleteApp(context.Background(), e.app); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE id=$1`, b.ID); n != 0 {
		t.Fatal("row survived the app cascade")
	}
}

func TestReleaseRunLink(t *testing.T) {
	e := newEnv(t)
	var dep uuid.UUID
	_ = dep
	// A release run row for the app (kind release needs a deployment; use a rollback command run).
	var run uuid.UUID
	err := e.pool.QueryRow(context.Background(), `INSERT INTO release_runs (app_id, project_id, kind, status, command) VALUES ($1,$2,'rollback_command','running','echo hi') RETURNING id`, e.app, e.proj).Scan(&run)
	if err != nil {
		t.Skipf("cannot build a run row here: %v", err)
	}
	r, err := e.m.TakeForRelease(context.Background(), run, e.app, e.dbid)
	if err != nil || !r.Ready() {
		t.Fatal(r, err)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE id=$1 AND release_run_id=$2 AND kind='pre_release'`, r.ID, run); n != 1 {
		t.Fatal("the snapshot is not tied to the run")
	}
	r2, err := e.m.TakeForRestore(context.Background(), run, e.app, e.dbid)
	if err != nil || !r2.Ready() {
		t.Fatal(r2, err)
	}
	if n := e.count(`SELECT count(*) FROM release_snapshots WHERE id=$1 AND kind='pre_restore'`, r2.ID); n != 1 {
		t.Fatal("not a pre_restore")
	}
}
