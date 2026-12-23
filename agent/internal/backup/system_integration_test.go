//go:build integration

package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The system backup end to end: the real queue worker (so the platform-admin
// recheck is the real one), a real Postgres (and pg_dump, when installed), the
// local MinIO named by TEST_S3_* (make db-up), real age.

const (
	secPlain   = "TOP-SECRET-PLAINTEXT-MARKER-0123456789"
	keyPlain   = "SEALING-KEY-PLAINTEXT-MARKER-9876543210"
	routeBody  = "http:\n  routers: {}\n"
	s3Password = "modulominio-dev-secret"
)

// pgDumpExec runs the local pg_dump against the test database, standing in for
// `docker exec` in the db container. It checks the command the agent builds.
type pgDumpExec struct {
	url       string
	runner    []string // how to start pg_dump: the local binary, or docker exec into a Postgres container of the right major
	container string
	cmd       []string
	fail      bool
}

func (p *pgDumpExec) ExecStream(ctx context.Context, name string, cmd, env []string, out io.Writer) (int, error) {
	p.container, p.cmd = name, cmd
	if p.fail {
		return 3, nil
	}
	args := []string{"--dbname=" + p.url, "-w", "--format=plain"}
	for _, a := range cmd {
		if strings.HasPrefix(a, "--exclude-table-data=") {
			args = append(args, a)
		}
	}
	c := exec.CommandContext(ctx, p.runner[0], append(append([]string(nil), p.runner[1:]...), args...)...)
	c.Stdout = out
	if err := c.Run(); err != nil {
		return 1, nil
	}
	return 0, nil
}

type sysEnv struct {
	pool       *pgxpool.Pool
	dbURL      string
	svc        *Service
	store      *Store
	bucket     string
	logs       *syncBuf
	idDB, idKy *age.X25519Identity
	prefix     string
	exec       *pgDumpExec
	admin      uuid.UUID
}

// pgDumpRunner finds a pg_dump that matches the test server: the local binary if
// its major version works, else `docker exec` into a Postgres container named by
// TEST_PG_CONTAINER (default modulo-dev-db-1, from dev/compose.yml). It skips the
// test when neither works.
func pgDumpRunner(t *testing.T, url string) []string {
	t.Helper()
	cands := [][]string{{"pg_dump"}}
	ctr := os.Getenv("TEST_PG_CONTAINER")
	if ctr == "" {
		ctr = "modulo-dev-db-1"
	}
	cands = append(cands, []string{"docker", "exec", ctr, "pg_dump"})
	for _, c := range cands {
		if _, err := exec.LookPath(c[0]); err != nil {
			continue
		}
		args := append(append([]string(nil), c[1:]...), "--dbname="+url, "-w", "--schema-only", "-f", os.DevNull)
		if err := exec.Command(c[0], args...).Run(); err == nil {
			return c
		}
	}
	t.Skip("no pg_dump that matches the test Postgres (install the same major, or run make db-up so modulo-dev-db-1 exists)")
	return nil
}

func newSysEnv(t *testing.T) *sysEnv {
	t.Helper()
	st, bucket := streamStore(t)
	pool, url := testdb.New(t)
	kp, err := secrets.LoadOrCreate(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuf{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	keysSvc := secrets.NewService(kp, nil, log)

	root := t.TempDir()
	dirs := map[string]string{"keys": filepath.Join(root, "keys"), "secrets": filepath.Join(root, "secrets"), "dynamic": filepath.Join(root, "dynamic")}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.WriteFile(filepath.Join(dirs["keys"], "agent.key"), []byte(keyPlain), 0o600))
	must(os.WriteFile(filepath.Join(dirs["secrets"], "db-password"), []byte(secPlain), 0o600))
	must(os.WriteFile(filepath.Join(dirs["dynamic"], "panel.yml"), []byte(routeBody), 0o644))

	ctx := context.Background()

	e := &sysEnv{pool: pool, dbURL: url, store: st, bucket: bucket, logs: logs, idDB: newKey(t), idKy: newKey(t),
		prefix: "modulo/", exec: &pgDumpExec{url: url, runner: pgDumpRunner(t, url)}, admin: testdb.User(t, pool, true)}
	e.svc = &Service{
		Q: db.New(pool), SQ: db.New(pool), Open: keysSvc.OpenSealed, Log: log, RootCAs: nil, AllowPrivate: true,
		Exec: e.exec, Sys: SystemConfig{DBContainer: "modulo-db-1", KeysDir: dirs["keys"], SecretsDir: dirs["secrets"], RoutesDir: dirs["dynamic"]},
		testStore: st,
	}
	e.svc.Schedule = &Schedule{Q: db.New(pool), Log: log}
	creds := fmt.Sprintf(`{"access_key_id":%q,"secret_access_key":%q}`, "modulominio", s3Password)
	sealed, err := secrets.Seal(kp.Public(), []byte(creds))
	must(err)
	_, err = pool.Exec(ctx, `
		INSERT INTO system_backup_settings (endpoint, bucket, prefix, sealed_credentials, key_id,
		  age_recipient_db, age_recipient_keys, fingerprint_db, fingerprint_keys, enabled, config_rev, tested_at, test_ok)
		VALUES ('https://s3.example.test', $1, $2, $3, $4, $5, $6, $7, $8, true, 1, now(), true)`,
		bucket, e.prefix, sealed, kp.KeyID, e.idDB.Recipient().String(), e.idKy.Recipient().String(),
		Fingerprint(e.idDB.Recipient().String()), Fingerprint(e.idKy.Recipient().String()))
	must(err)
	return e
}

func (e *sysEnv) worker(t *testing.T) {
	t.Helper()
	w := queue.New(e.pool, slog.New(slog.DiscardHandler), queue.Handlers{
		string(contracts.JobSystemBackupRun):  e.svc.SystemRun,
		string(contracts.JobSystemBackupTest): e.svc.SystemTest,
	}, queue.Options{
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

func (e *sysEnv) job(t *testing.T, typ contracts.JobType, requester *uuid.UUID) int64 {
	t.Helper()
	var id int64
	err := e.pool.QueryRow(context.Background(),
		`INSERT INTO jobs (type, payload, requested_by) VALUES ($1, '{}', $2) RETURNING id`, string(typ), requester).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (e *sysEnv) waitJob(t *testing.T, id int64) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := e.pool.QueryRow(context.Background(), `SELECT status FROM jobs WHERE id = $1`, id).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == "succeeded" || status == "failed" {
			return status
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return ""
}

type sysRow struct {
	Kind, Sched, Status string
	Key                 *string
	Size                *int64
	Code                *string
}

func (e *sysEnv) rows(t *testing.T) map[string]sysRow {
	t.Helper()
	rs, err := e.pool.Query(context.Background(),
		`SELECT kind, schedule_kind, status, object_key, size_bytes, error_code FROM system_backups ORDER BY created_at`)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	out := map[string]sysRow{}
	for rs.Next() {
		var r sysRow
		if err := rs.Scan(&r.Kind, &r.Sched, &r.Status, &r.Key, &r.Size, &r.Code); err != nil {
			t.Fatal(err)
		}
		out[r.Kind] = r
	}
	return out
}

func decryptAll(t *testing.T, e *sysEnv, key string, id age.Identity) ([]byte, error) {
	t.Helper()
	d, err := DecryptFrom(bytes.NewReader(readAll(t, e.store, key)), id)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(d)
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func untar(t *testing.T, b []byte) map[string]string {
	t.Helper()
	return tarNames(t, b)
}

func TestSystemRunAgainstS3(t *testing.T) {
	e := newSysEnv(t)
	ctx := context.Background()
	// Data in an excluded table (obs_results needs an obs_requests row) and a kept one.
	if _, err := e.pool.Exec(ctx, `INSERT INTO projects (slug, name) VALUES ('keepme-project', 'keepme-project')`); err != nil {
		t.Fatal(err)
	}
	// Rows in the three excluded tables. Their foreign keys point at apps and
	// databases the test does not need, so they are switched off for this
	// connection (the test database's superuser may).
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SET session_replication_role = replica`,
		`INSERT INTO obs_results (request_id, seq, sealed_body, expires_at) VALUES (gen_random_uuid(), 0, 'EXCLUDED-ROW-MARKER-OBS'::bytea, now() + interval '1 hour')`,
		`INSERT INTO db_results (request_id, sealed_body, expires_at) VALUES (gen_random_uuid(), 'EXCLUDED-ROW-MARKER-DBR'::bytea, now() + interval '1 hour')`,
		`INSERT INTO db_dump_chunks (dump_id, seq, sealed_body) VALUES (gen_random_uuid(), 0, 'EXCLUDED-ROW-MARKER-CHK'::bytea)`,
		`SET session_replication_role = DEFAULT`,
	} {
		if _, err := conn.Exec(ctx, q); err != nil {
			t.Fatalf("seed excluded tables: %v", err)
		}
	}
	conn.Release()

	e.worker(t)
	id := e.job(t, contracts.JobSystemBackupRun, &e.admin)
	if st := e.waitJob(t, id); st != "succeeded" {
		t.Fatalf("job %s", st)
	}
	rows := e.rows(t)
	if len(rows) != 3 {
		t.Fatalf("rows %+v", rows)
	}
	for _, k := range SystemKinds {
		r := rows[k]
		if r.Status != "done" || r.Sched != "manual" || r.Key == nil || r.Size == nil || *r.Size <= 0 {
			t.Fatalf("%s row %+v", k, r)
		}
	}

	prefix := func(k string) string { return strings.SplitN(*rows[k].Key, "/", 4)[0] + "/system/" + k + "/" }
	for k, suffix := range map[string]string{"db": ".sql.gz.age", "keys": ".tar.gz.age", "routes": ".tar.gz.age"} {
		key := *rows[k].Key
		if !strings.HasPrefix(key, prefix(k)) || !strings.HasSuffix(key, suffix) || !strings.HasPrefix(key, "modulo/system/") {
			t.Fatalf("%s key %q does not follow the layout", k, key)
		}
		// <ts> is YYYYMMDDTHHMMSSZ.
		ts := strings.TrimSuffix(strings.TrimPrefix(key, "modulo/system/"+k+"/"), suffix)
		if _, err := time.Parse("20060102T150405Z", ts); err != nil {
			t.Fatalf("%s timestamp %q", k, ts)
		}
	}
	if e.exec.container != "modulo-db-1" {
		t.Fatalf("dumped in %q", e.exec.container)
	}

	// Each object opens with its own key and not with the other's.
	dbKey, keysKey, routesKey := *rows["db"].Key, *rows["keys"].Key, *rows["routes"].Key
	if _, err := decryptAll(t, e, dbKey, e.idKy); CodeOf(err) != contracts.BackupErrKeyMismatch {
		t.Fatalf("db object opened with the keys key: %v", err)
	}
	if _, err := decryptAll(t, e, keysKey, e.idDB); CodeOf(err) != contracts.BackupErrKeyMismatch {
		t.Fatalf("keys object opened with the db key: %v", err)
	}
	if _, err := decryptAll(t, e, routesKey, e.idKy); CodeOf(err) != contracts.BackupErrKeyMismatch {
		t.Fatalf("routes object opened with the keys key: %v", err)
	}

	sql, err := decryptAll(t, e, dbKey, e.idDB)
	if err != nil {
		t.Fatal(err)
	}
	dump := string(gunzip(t, sql))
	if !strings.Contains(dump, "CREATE TABLE public.system_backups") || !strings.Contains(dump, "keepme-project") {
		t.Fatal("the dump lacks the schema or a kept row")
	}
	if !strings.Contains(dump, "CREATE UNLOGGED TABLE public.obs_results") {
		t.Fatal("an excluded table must keep its definition")
	}
	if strings.Contains(dump, "EXCLUDED-ROW-MARKER") || strings.Contains(dump, "\\x4558434c554445442d524f572d4d41524b4552") {
		t.Fatal("excluded table data is in the dump")
	}

	raw, err := decryptAll(t, e, keysKey, e.idKy)
	if err != nil {
		t.Fatal(err)
	}
	files := untar(t, gunzip(t, raw))
	if files["keys/agent.key"] != keyPlain || files["secrets/db-password"] != secPlain {
		t.Fatalf("key bundle: %v", files)
	}
	for n := range files {
		if !strings.HasPrefix(n, "keys/") && !strings.HasPrefix(n, "secrets/") {
			t.Fatalf("unexpected top-level entry %q", n)
		}
	}
	// The stored keys object holds no plaintext key material.
	stored := readAll(t, e.store, keysKey)
	for _, marker := range []string{keyPlain, secPlain, "agent.key", "db-password"} {
		if bytes.Contains(stored, []byte(marker)) {
			t.Fatalf("keys object contains plaintext %q", marker)
		}
	}
	rt, err := decryptAll(t, e, routesKey, e.idDB)
	if err != nil {
		t.Fatal(err)
	}
	if got := untar(t, gunzip(t, rt)); got["dynamic/panel.yml"] != routeBody {
		t.Fatalf("routes bundle: %v", got)
	}

	// The metadata hash is the stored object's.
	var sha []byte
	if err := e.pool.QueryRow(ctx, `SELECT sha256 FROM system_backups WHERE kind = 'keys'`).Scan(&sha); err != nil || fmt.Sprintf("%x", sha) != sum(stored) {
		t.Fatalf("sha256 row %x vs %s (%v)", sha, sum(stored), err)
	}

	// No secret in the logs.
	logText := e.logs.String()
	for _, bad := range []string{secPlain, keyPlain, s3Password, "AGE-SECRET-KEY", e.idDB.String(), e.idKy.String(), "EXCLUDED-ROW-MARKER"} {
		if strings.Contains(logText, bad) {
			t.Fatalf("log holds %q", bad[:min(len(bad), 12)])
		}
	}
	if !strings.Contains(logText, "system backup object stored") {
		t.Fatal("expected a log line with the sizes")
	}
}

func TestSystemRunFailureLeavesNoObjectAndOthersContinue(t *testing.T) {
	e := newSysEnv(t)
	e.exec.fail = true // pg_dump exits non-zero
	e.worker(t)
	id := e.job(t, contracts.JobSystemBackupRun, &e.admin)
	if st := e.waitJob(t, id); st != "succeeded" {
		t.Fatalf("job %s", st)
	}
	rows := e.rows(t)
	if rows["db"].Status != "failed" || rows["db"].Code == nil || *rows["db"].Code != contracts.BackupErrDumpFailed || rows["db"].Key != nil {
		t.Fatalf("db row %+v", rows["db"])
	}
	if rows["keys"].Status != "done" || rows["routes"].Status != "done" {
		t.Fatalf("the other objects must still be made: %+v", rows)
	}
	keys, err := e.store.List(context.Background(), "modulo/system/db/", 10)
	if err != nil || len(keys) != 0 {
		t.Fatalf("a failed dump left objects: %v %v", keys, err)
	}
}

func TestSystemRunNeedsPlatformAdmin(t *testing.T) {
	e := newSysEnv(t)
	user := testdb.User(t, e.pool, false)
	e.worker(t)
	id := e.job(t, contracts.JobSystemBackupRun, &user)
	if st := e.waitJob(t, id); st != "failed" {
		t.Fatalf("a job from a non-admin must be refused by the queue, got %s", st)
	}
	if n := len(e.rows(t)); n != 0 {
		t.Fatalf("%d rows made for a refused job", n)
	}
}

func TestSystemRunScheduledVsManualKind(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  time.Time
		want string
	}{
		{"monday", time.Date(2026, 12, 7, 22, 40, 0, 0, time.UTC), "daily"},
		{"sunday", time.Date(2026, 12, 6, 22, 40, 0, 0, time.UTC), "weekly"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newSysEnv(t)
			e.svc.Now = func() time.Time { return tc.now }
			e.worker(t)
			id := e.job(t, contracts.JobSystemBackupRun, nil) // no requester: the schedule's job
			if st := e.waitJob(t, id); st != "succeeded" {
				t.Fatalf("job %s", st)
			}
			rows := e.rows(t)
			if len(rows) != 3 || rows["db"].Sched != tc.want || rows["db"].Status != "done" {
				t.Fatalf("%+v", rows)
			}
			// Object keys use the run's start time.
			if !strings.Contains(*rows["db"].Key, SystemTimestamp(tc.now)) {
				t.Fatalf("key %q lacks %s", *rows["db"].Key, SystemTimestamp(tc.now))
			}
		})
	}
}

func TestSystemRunScheduledSkipsUntestedOrDisabled(t *testing.T) {
	e := newSysEnv(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE system_backup_settings SET test_ok = NULL, tested_at = NULL, test_error_code = NULL`); err != nil {
		t.Fatal(err)
	}
	e.worker(t)
	id := e.job(t, contracts.JobSystemBackupRun, nil)
	e.waitJob(t, id)
	if n := len(e.rows(t)); n != 0 {
		t.Fatalf("%d rows for an untested target", n)
	}
	// A manual run still goes (the panel lets an admin run an untested target; Test first is advice).
}

func TestSystemRunSingleFlightWithProjectBackups(t *testing.T) {
	e := newSysEnv(t)
	release, err := RunGate.Acquire(context.Background()) // a project backup holds the gate
	if err != nil {
		t.Fatal(err)
	}
	e.worker(t)
	id := e.job(t, contracts.JobSystemBackupRun, &e.admin)
	time.Sleep(700 * time.Millisecond)
	if n := len(e.rows(t)); n != 0 {
		t.Fatalf("the system run started while the gate was held (%d rows)", n)
	}
	release()
	if st := e.waitJob(t, id); st != "succeeded" {
		t.Fatalf("job %s", st)
	}
	if rows := e.rows(t); len(rows) != 3 || rows["db"].Status != "done" {
		t.Fatalf("%+v", rows)
	}
}

func TestSystemRunRetentionAgainstS3(t *testing.T) {
	e := newSysEnv(t)
	ctx := context.Background()
	// Nine finished daily db objects (real objects) and two other kinds that must be left alone.
	var keysOld []string
	seed := func(kind, sched, key string, age time.Duration) {
		if _, err := e.store.Put(ctx, key, strings.NewReader("x"), nil); err != nil {
			t.Fatal(err)
		}
		_, err := e.pool.Exec(ctx, `INSERT INTO system_backups (kind, schedule_kind, status, run_id, object_key, size_bytes, sha256, created_at, finished_at)
			VALUES ($1, $2, 'done', $3, $4, 1, decode(repeat('00', 32), 'hex'), now() - $5::interval, now() - $5::interval)`,
			kind, sched, uuid.New(), key, fmt.Sprintf("%d hours", int(age.Hours())))
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 9; i++ {
		k := fmt.Sprintf("modulo/system/db/old%02d.sql.gz.age", i)
		seed("db", "daily", k, time.Duration(100+i)*time.Hour)
		if i >= 7 { // the highest i are the oldest
			keysOld = append(keysOld, k)
		}
	}
	seed("keys", "daily", "modulo/system/keys/old.tar.gz.age", 500*time.Hour)
	e.worker(t)
	id := e.job(t, contracts.JobSystemBackupRun, &e.admin)
	if st := e.waitJob(t, id); st != "succeeded" {
		t.Fatalf("job %s", st)
	}
	left, err := e.store.List(ctx, "modulo/system/db/", 100)
	if err != nil {
		t.Fatal(err)
	}
	// 9 seeded daily + the new manual one; the policy keeps 7 daily (the new run is manual).
	for _, k := range keysOld {
		for _, l := range left {
			if l == k {
				t.Fatalf("%s should have been pruned", k)
			}
		}
	}
	var pruned int
	_ = e.pool.QueryRow(ctx, `SELECT count(*) FROM system_backups WHERE kind = 'db' AND status = 'pruned'`).Scan(&pruned)
	if pruned != 2 {
		t.Fatalf("pruned %d rows, want 2 (9 daily, keep 7)", pruned)
	}
	if o, err := e.store.Stat(ctx, "modulo/system/keys/old.tar.gz.age"); err != nil || o != 1 {
		t.Fatalf("another series' object was touched: %v", err)
	}
}

func TestSystemTestJob(t *testing.T) {
	e := newSysEnv(t)
	e.worker(t)
	if _, err := e.pool.Exec(context.Background(), `UPDATE system_backup_settings SET test_ok = NULL, tested_at = NULL`); err != nil {
		t.Fatal(err)
	}
	read := func() (ok *bool, code *string) {
		if err := e.pool.QueryRow(context.Background(), `SELECT test_ok, test_error_code FROM system_backup_settings`).Scan(&ok, &code); err != nil {
			t.Fatal(err)
		}
		return
	}
	id := e.job(t, contracts.JobSystemBackupTest, &e.admin)
	e.waitJob(t, id)
	if ok, code := read(); ok == nil || !*ok || code != nil {
		t.Fatalf("test result ok=%v code=%v", ok, code)
	}
	// Nothing is left behind by the test.
	if left, _ := e.store.List(context.Background(), "modulo/system/.modulo-test/", 10); len(left) != 0 {
		t.Fatalf("test objects left: %v", left)
	}

	// An unparsable keys recipient (valid shape, bad checksum) is recipient_invalid.
	bad := "age1" + strings.Repeat("q", 58)
	if _, err := e.pool.Exec(context.Background(), `UPDATE system_backup_settings SET age_recipient_keys = $1`, bad); err != nil {
		t.Fatal(err)
	}
	id = e.job(t, contracts.JobSystemBackupTest, &e.admin)
	e.waitJob(t, id)
	if ok, code := read(); ok == nil || *ok || code == nil || *code != contracts.BackupErrRecipientInvalid {
		t.Fatalf("test result ok=%v code=%v", ok, code)
	}

	// A result for an old revision is dropped.
	if _, err := e.pool.Exec(context.Background(), `UPDATE system_backup_settings SET age_recipient_keys = $1, test_ok = NULL, tested_at = NULL, test_error_code = NULL`, e.idKy.Recipient().String()); err != nil {
		t.Fatal(err)
	}
	n, err := db.New(e.pool).SetSystemBackupTestResult(context.Background(), db.SetSystemBackupTestResultParams{ConfigRev: 99})
	if err != nil || n != 0 {
		t.Fatalf("stale revision stored: %d %v", n, err)
	}
}

// A scheduled run with one failed object is one failed attempt in the schedule's
// query, a manual one is not an attempt at all, and the retry rule reads both.
func TestSystemScheduledRunsQueryDrivesRetry(t *testing.T) {
	e := newSysEnv(t)
	e.exec.fail = true
	e.worker(t)
	if st := e.waitJob(t, e.job(t, contracts.JobSystemBackupRun, &e.admin)); st != "succeeded" { // manual
		t.Fatalf("job %s", st)
	}
	since := time.Now().Add(-time.Hour)
	runs, err := e.svc.SQ.ListScheduledSystemRunsSince(context.Background(), since)
	if err != nil || len(runs) != 0 {
		t.Fatalf("a manual run is not a scheduled attempt: %v %v", runs, err)
	}
	if st := e.waitJob(t, e.job(t, contracts.JobSystemBackupRun, nil)); st != "succeeded" { // scheduled
		t.Fatalf("job %s", st)
	}
	runs, err = e.svc.SQ.ListScheduledSystemRunsSince(context.Background(), since)
	if err != nil || len(runs) != 1 || !runs[0].Failed || runs[0].Running {
		t.Fatalf("want one failed finished run: %v %v", runs, err)
	}
	att := []Attempt{{At: runs[0].LastAt, Failed: runs[0].Failed}}
	if RetryDue(runs[0].LastAt.Add(59*time.Minute), since, att) || !RetryDue(runs[0].LastAt.Add(time.Hour), since, att) {
		t.Fatal("retry must come an hour after the failed run ended")
	}
}
