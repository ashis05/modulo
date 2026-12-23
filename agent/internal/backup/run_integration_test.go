//go:build integration

package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
)

// The project backup_run, backup_prune and schedule source against a real
// database, a real S3 server (the TLS MinIO of the S3 tests: the target's endpoint
// column only accepts https) and, where noted, real Docker.

type runEnv struct {
	*jobEnv
	logs  *syncBuf
	proj  uuid.UUID
	admin uuid.UUID
	dev   uuid.UUID
	age   string // the project's age private key
	// fault, when set, fails the apply step of an attempt with the code it returns
	// (the injection point behind Service.applyFault).
	fault atomic.Pointer[func(attempt int) string]
}

func newRunEnv(t *testing.T, dk dockerx.Docker) *runEnv {
	t.Helper()
	e, logs := newJobEnv(t)
	e.svc.DB = db.New(e.pool)
	e.svc.Pool = e.pool
	e.svc.Docker = dk
	e.svc.RetryBackoff = 30 * time.Millisecond
	// The real removal path a failed restore uses: dbmgr's own database delete.
	e.svc.Scratch = &dbmgr.Service{Store: e.svc.DB, Docker: dk, Locker: noLock{}, Log: e.svc.Log}
	r := &runEnv{jobEnv: e, logs: logs}
	r.proj = testdb.Project(t, e.pool, "pa-"+uuid.NewString()[:6])
	r.admin = testdb.User(t, e.pool, false)
	r.dev = testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, r.proj, r.admin, "admin")
	testdb.Member(t, e.pool, r.proj, r.dev, "developer")
	r.age = e.target(t, r.proj, e.srv.SecretKey, testBucket)
	r.tested(t, true)
	return r
}

func (r *runEnv) tested(t *testing.T, ok bool) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(),
		`UPDATE project_backup_targets SET tested_at = now(), test_ok = $2, test_error_code = NULL WHERE project_id = $1`, r.proj, ok); err != nil {
		t.Fatal(err)
	}
}

// database inserts a ready database with passwords sealed to the agent's key.
func (r *runEnv) database(t *testing.T, slug, kind, version, appPw, adminPw string) uuid.UUID {
	t.Helper()
	img, err := dbmgr.ImageFor(kind, version)
	if err != nil {
		t.Fatal(err)
	}
	row, err := r.svc.DB.CreateDatabase(context.Background(), db.CreateDatabaseParams{
		ProjectID: r.proj, Slug: slug, Kind: kind, Version: version, MemoryMb: 64, CpuMillis: 100, DiskQuotaMb: 128, CreatedVia: "panel",
	})
	if err != nil {
		t.Fatal(err)
	}
	seal := func(s string) []byte {
		b, err := secrets.Seal(r.kp.Public(), []byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var admin []byte
	if kind == "redis" {
		admin = seal(adminPw)
	}
	if _, err := r.pool.Exec(context.Background(), `UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$3, sealed_rw_password=$4,
		sealed_admin_password=$5, key_id=$6, image_ref=$7 WHERE id=$1`, row.ID, seal(appPw), seal("ro"), seal("rw"), admin, r.kp.KeyID, img.Ref); err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func (r *runEnv) setStatus(t *testing.T, dbid uuid.UUID, status string) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), `UPDATE databases SET status=$2 WHERE id=$1`, dbid, status); err != nil {
		t.Fatal(err)
	}
}

type queued struct {
	b   db.Backup
	job db.Job
}

// backup plays the panel (or the schedule): the backups row, queued, and its job.
func (r *runEnv) backup(t *testing.T, dbid uuid.UUID, slug, dbKind, version string, kind contracts.BackupKind, requester *uuid.UUID) queued {
	t.Helper()
	var req uuid.NullUUID
	if requester != nil {
		req = uuid.NullUUID{UUID: *requester, Valid: true}
	}
	b, err := r.svc.DB.InsertBackup(context.Background(), db.InsertBackupParams{
		ProjectID: r.proj, DatabaseID: dbid, DatabaseSlug: slug, DatabaseKind: dbKind,
		EngineVersion: pgtype.Text{String: version, Valid: true}, Kind: string(kind), RequestedBy: req,
	})
	if err != nil {
		t.Fatal(err)
	}
	pl := fmt.Sprintf(`{"backup_id":%q}`, b.ID)
	id := testdb.Job(t, r.pool, "backup_run", pl, &r.proj, requester)
	return queued{b: b, job: db.Job{ID: id, Type: "backup_run", Payload: []byte(pl),
		ProjectID: uuid.NullUUID{UUID: r.proj, Valid: true}, RequestedBy: req}}
}

type backupRow struct {
	Status, Code, Key, FP, Engine string
	Size                          int64
	Sum                           []byte
}

func (r *runEnv) row(t *testing.T, id uuid.UUID) backupRow {
	t.Helper()
	var b backupRow
	if err := r.pool.QueryRow(context.Background(), `SELECT status, coalesce(error_code,''), coalesce(object_key,''), coalesce(recipient_fingerprint,''),
		coalesce(engine_version,''), coalesce(size_bytes,0), coalesce(sha256,''::bytea) FROM backups WHERE id=$1`, id).
		Scan(&b.Status, &b.Code, &b.Key, &b.FP, &b.Engine, &b.Size, &b.Sum); err != nil {
		t.Fatal(err)
	}
	return b
}

func (r *runEnv) bucketKeys(t *testing.T) []string {
	t.Helper()
	keys, err := r.srv.store(t, testBucket).List(context.Background(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	return keys
}

func (r *runEnv) noStrayUploads(t *testing.T) {
	t.Helper()
	left, err := r.srv.store(t, testBucket).ListIncompleteUploads(context.Background(), "")
	if err != nil || len(left) != 0 {
		t.Fatalf("stray multipart uploads: %v %v", left, err)
	}
}

func (r *runEnv) object(t *testing.T, key string) []byte {
	t.Helper()
	rc, err := r.srv.store(t, testBucket).Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// plain decrypts a backup with the project's key and gunzips it.
func (r *runEnv) plain(t *testing.T, obj []byte) []byte {
	t.Helper()
	id, err := ParseIdentity(r.age)
	if err != nil {
		t.Fatal(err)
	}
	dr, err := DecryptFrom(bytes.NewReader(obj), id)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(dr)
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *runEnv) workers(t *testing.T) {
	t.Helper()
	r.run(t, queue.Handlers{"backup_run": r.svc.Run, "backup_prune": r.svc.Prune})
}

// fakeDocker answers every helper with the given bytes and exit code.
func fakeDocker(data []byte, exit int) *dockerx.Fake {
	return &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		_, err := w.Write(data)
		return exit, err
	}}
}

func claimed(f *dockerx.Fake) int { return len(f.OneShotStreamCalls) }

// ---- the full path, real Docker ------------------------------------------------

func dockerCLI(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func realDocker(t *testing.T, imageRefs ...string) dockerx.Docker {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	for _, ref := range imageRefs {
		if err := exec.Command("docker", "image", "inspect", ref).Run(); err != nil {
			t.Skipf("image %s is not on this machine", ref)
		}
	}
	dk, err := dockerx.New()
	if err != nil {
		t.Skip("docker client:", err)
	}
	t.Cleanup(func() { _ = dk.Close() })
	return dk
}

func projectNetwork(t *testing.T, project uuid.UUID) string {
	t.Helper()
	name := dockerx.NetworkName(project.String())
	dockerCLI(t, "", "network", "create", name)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", name).Run() })
	return name
}

func startContainer(t *testing.T, prefix string, args ...string) string {
	t.Helper()
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	name := prefix + hex.EncodeToString(rnd[:])
	dockerCLI(t, "", append([]string{"run", "-d", "--name", name}, args...)...)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	return name
}

// realPg starts a Postgres whose database "app" is owned by a plain (non-super)
// role "app", as in production, and waits for it.
func realPg(t *testing.T, image, network, host, appPw string) string {
	t.Helper()
	name := startContainer(t, "test-pg-", "--network", network, "--network-alias", host,
		"-e", "POSTGRES_USER=modulo_admin", "-e", "POSTGRES_PASSWORD=adminpw", "-e", "POSTGRES_DB=postgres", image)
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, err := exec.Command("docker", "exec", name, "psql", "-h", "127.0.0.1", "-U", "modulo_admin", "-d", "postgres", "-Atc", "select 1").CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("postgres did not start: %s", out)
		}
		time.Sleep(500 * time.Millisecond)
	}
	psql(t, name, "modulo_admin", "postgres", fmt.Sprintf(`CREATE ROLE app LOGIN PASSWORD '%s'`, appPw), "adminpw")
	psql(t, name, "modulo_admin", "postgres", `CREATE DATABASE app OWNER app`, "adminpw")
	return name
}

func psql(t *testing.T, container, user, dbname, sql, pw string) string {
	t.Helper()
	out, err := exec.Command("docker", "exec", "-e", "PGPASSWORD="+pw, container, "psql", "-h", "127.0.0.1", "-U", user, "-d", dbname,
		"-v", "ON_ERROR_STOP=1", "-Atq", "-c", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func psqlStdin(t *testing.T, container, user, dbname, pw string, stdin []byte) {
	t.Helper()
	cmd := exec.Command("docker", "exec", "-i", "-e", "PGPASSWORD="+pw, container, "psql", "-h", "127.0.0.1", "-U", user, "-d", dbname, "-v", "ON_ERROR_STOP=1", "-q")
	cmd.Stdin = bytes.NewReader(stdin)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore: %v\n%.2000s", err, out)
	}
}

const seedSQL = `
CREATE EXTENSION pgcrypto;
CREATE SEQUENCE ticket_seq START 1000;
CREATE TABLE customers (id serial PRIMARY KEY, name text NOT NULL, note text, tags text[]);
CREATE TABLE orders (id bigserial PRIMARY KEY, customer_id int REFERENCES customers(id), total numeric(12,2), placed timestamptz DEFAULT '2026-01-01 00:00:00+00');
CREATE INDEX orders_customer_idx ON orders (customer_id);
CREATE VIEW big_orders AS SELECT * FROM orders WHERE total > 100;
INSERT INTO customers (name, note, tags) SELECT 'cust ' || g, 'héllo ☃ ''quoted'' "dq" ' || g, ARRAY['a','b' || g] FROM generate_series(1, 500) g;
INSERT INTO orders (customer_id, total) SELECT (g % 500) + 1, g * 1.25 FROM generate_series(1, 5000) g;
SELECT nextval('ticket_seq') FROM generate_series(1, 7);
CREATE TABLE tenant_notes (id int PRIMARY KEY, body text);
INSERT INTO tenant_notes VALUES (1, 'one'), (2, 'two');
ALTER TABLE tenant_notes ENABLE ROW LEVEL SECURITY;
CREATE POLICY all_rows ON tenant_notes USING (true);
CREATE TABLE blobs (id int, oid oid);
INSERT INTO blobs SELECT 1, lo_from_bytea(0, 'large object bytes 0123456789'::bytea);
CREATE TABLE secrets_canary (id int, v text);
INSERT INTO secrets_canary VALUES (1, '@CANARY@');
`

const checksumsSQL = `
SELECT 'customers', count(*), md5(string_agg(c::text, ',' ORDER BY id)) FROM customers c
UNION ALL SELECT 'orders', count(*), md5(string_agg(o::text, ',' ORDER BY id)) FROM orders o
UNION ALL SELECT 'tenant_notes', count(*), md5(string_agg(n::text, ',' ORDER BY id)) FROM tenant_notes n
UNION ALL SELECT 'canary', count(*), md5(string_agg(c::text, ',')) FROM secrets_canary c
UNION ALL SELECT 'blob', count(*), md5(string_agg(encode(lo_get(oid), 'hex'), ',')) FROM blobs
UNION ALL SELECT 'seq', 1, (SELECT last_value FROM ticket_seq)::text
UNION ALL SELECT 'view', count(*), '' FROM big_orders
ORDER BY 1;`

// End to end: a backup of a real, seeded database lands in the
// bucket encrypted, decrypts with the project's key (in Go and with the real age
// binary), and restores with psql into an empty database with every checksum equal.
func TestBackupRunRealPostgres(t *testing.T) {
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	dk := realDocker(t, img.Ref)
	e := newRunEnv(t, dk)
	network := projectNetwork(t, e.proj)
	appPw := "app-password-" + hex.EncodeToString(randBytes(6))
	canary := "CANARY-" + hex.EncodeToString(randBytes(24))
	pg := realPg(t, img.Ref, network, "main-pg", appPw)
	psqlStdin(t, pg, "app", "app", appPw, []byte(strings.ReplaceAll(seedSQL, "@CANARY@", canary)))
	dbid := e.database(t, "main-pg", "postgres", "18", appPw, "")
	e.workers(t)

	q := e.backup(t, dbid, "main-pg", "postgres", "18", contracts.BackupManual, &e.admin)
	waitJob(t, e.pool, q.job.ID, "succeeded")
	b := e.row(t, q.b.ID)
	if b.Status != "done" || b.Code != "" {
		t.Fatalf("row: %+v", b)
	}
	if !strings.HasPrefix(b.Key, "modulo/") || !strings.Contains(b.Key, "/main-pg/manual/") || !strings.HasSuffix(b.Key, ".sql.gz.age") {
		t.Errorf("object key %q", b.Key)
	}
	if b.Engine != "18" || b.FP == "" {
		t.Errorf("row: %+v", b)
	}

	obj := e.object(t, b.Key)
	if int64(len(obj)) != b.Size {
		t.Errorf("size %d, object %d", b.Size, len(obj))
	}
	if sum := sha256.Sum256(obj); !bytes.Equal(sum[:], b.Sum) {
		t.Error("sha256 does not match the stored object")
	}
	if bytes.Contains(obj, []byte(canary)) {
		t.Fatal("the plaintext canary is in the stored object")
	}
	plain := e.plain(t, obj)
	if !bytes.Contains(plain, []byte(canary)) {
		t.Fatal("the decrypted dump does not hold the data")
	}

	t.Run("the wrong key cannot open it", func(t *testing.T) {
		other := newKey(t)
		dr, err := DecryptFrom(bytes.NewReader(obj), other)
		if err == nil {
			_, err = io.ReadAll(dr)
		}
		if err == nil {
			t.Fatal("a wrong key decrypted the backup")
		}
	})

	t.Run("real age and psql restore it into an empty database", func(t *testing.T) {
		if _, err := exec.LookPath("age"); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatal("the age binary is missing")
			}
			t.Skip("no age binary")
		}
		dir := t.TempDir()
		kf, of := filepath.Join(dir, "key.txt"), filepath.Join(dir, "backup.sql.gz.age")
		if err := os.WriteFile(kf, []byte(e.age+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(of, obj, 0o600); err != nil {
			t.Fatal(err)
		}
		sqlText, err := exec.Command("sh", "-c", fmt.Sprintf("age -d -i %q %q | gunzip", kf, of)).Output()
		if err != nil {
			t.Fatalf("age -d: %v", err)
		}
		if !bytes.Equal(sqlText, plain) {
			t.Error("the age binary and the Go code disagree")
		}
		psql(t, pg, "modulo_admin", "postgres", "CREATE DATABASE restored", "adminpw")
		psqlStdin(t, pg, "modulo_admin", "restored", "adminpw", sqlText)
		want := psql(t, pg, "app", "app", checksumsSQL, appPw)
		got := psql(t, pg, "modulo_admin", "restored", checksumsSQL, "adminpw")
		if want == "" || got != want {
			t.Fatalf("restored data differs\nwant:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("nothing is left behind", func(t *testing.T) {
		e.noStrayUploads(t)
		if left := dockerCLI(t, "", "ps", "-a", "-q", "--filter", "label="+contracts.LabelDump+"=1"); left != "" {
			t.Errorf("dump helpers left: %s", left)
		}
		scanForCanary(t, canary)
	})

	t.Run("a prune job was queued for the database", func(t *testing.T) {
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type='backup_prune' AND payload->>'database_id' = '`+dbid.String()+`'`); n != 1 {
			t.Errorf("%d prune jobs", n)
		}
	})

	t.Run("the audit rows and logs hold no secret", func(t *testing.T) {
		var meta string
		if err := e.pool.QueryRow(context.Background(), `SELECT string_agg(metadata::text, ' ') FROM audit_log WHERE action LIKE 'backup.%'`).Scan(&meta); err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{appPw, canary, e.age, e.srv.SecretKey, e.srv.AccessKey} {
			if strings.Contains(e.logs.String(), leak) || strings.Contains(meta, leak) {
				t.Errorf("a log line or audit row holds %q", leak[:8])
			}
		}
		if !strings.Contains(e.logs.String(), "backup done") {
			t.Error("nothing was logged")
		}
	})

	t.Run("a table with FORCE ROW LEVEL SECURITY fails visibly as rls_forced", func(t *testing.T) {
		psql(t, pg, "app", "app", "ALTER TABLE tenant_notes FORCE ROW LEVEL SECURITY", appPw)
		before := len(e.bucketKeys(t))
		q := e.backup(t, dbid, "main-pg", "postgres", "18", contracts.BackupManual, &e.admin)
		waitJob(t, e.pool, q.job.ID, "succeeded")
		if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != contracts.BackupErrRlsForced || b.Key != "" {
			t.Fatalf("row: %+v", b)
		}
		if len(e.bucketKeys(t)) != before {
			t.Error("a failed dump left an object")
		}
		e.noStrayUploads(t)
	})

	t.Run("a wrong database password is db_unavailable", func(t *testing.T) {
		psql(t, pg, "modulo_admin", "postgres", "ALTER ROLE app PASSWORD 'changed-behind-our-back'", "adminpw")
		q := e.backup(t, dbid, "main-pg", "postgres", "18", contracts.BackupManual, &e.admin)
		waitJob(t, e.pool, q.job.ID, "succeeded")
		if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != contracts.BackupErrDbUnavailable {
			t.Fatalf("row: %+v", b)
		}
		if strings.Contains(e.logs.String(), "changed-behind") {
			t.Error("the password is in the log")
		}
	})
}

// scanForCanary looks for the plaintext canary in the temp directory (two levels
// deep, recent files): the pipe never writes the dump to disk.
func scanForCanary(t *testing.T, canary string) {
	t.Helper()
	root := os.TempDir()
	cut := time.Now().Add(-30 * time.Minute)
	base := strings.Count(root, string(filepath.Separator))
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if strings.Count(p, string(filepath.Separator))-base >= 3 {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(cut) || info.Size() > 64<<20 {
			return nil
		}
		if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte(canary)) && !strings.HasSuffix(p, ".go") {
			t.Errorf("the plaintext canary is on disk in %s", p)
		}
		return nil
	})
}

// ---- the job, with a fake helper --------------------------------------------

func TestBackupRunOutcomes(t *testing.T) {
	data := append([]byte("-- a fake dump\n"), randBytes(200_000)...)
	cases := []struct {
		name string
		exit int
		out  []byte
		want string
	}{
		{"success", 0, data, ""},
		{"pg_dump fails", 1, []byte("partial"), contracts.BackupErrDumpFailed},
		{"rls forced", exitRLS, nil, contracts.BackupErrRlsForced},
		{"database refuses", exitUnavailable, nil, contracts.BackupErrDbUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := fakeDocker(c.out, c.exit)
			e := newRunEnv(t, f)
			dbid := e.database(t, "main", "postgres", "18", "app-pw-QQ12", "")
			q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
			if err := e.svc.Run(context.Background(), q.job); err != nil {
				t.Fatal(err)
			}
			b := e.row(t, q.b.ID)
			if c.want == "" {
				if b.Status != "done" || len(e.bucketKeys(t)) != 1 {
					t.Fatalf("row %+v, keys %v", b, e.bucketKeys(t))
				}
				return
			}
			if b.Status != "failed" || b.Code != c.want || b.Key != "" {
				t.Fatalf("row: %+v", b)
			}
			if k := e.bucketKeys(t); len(k) != 0 {
				t.Errorf("a failed backup left objects: %v", k)
			}
			e.noStrayUploads(t)
		})
	}
}

func TestBackupRunRefusals(t *testing.T) {
	f := fakeDocker([]byte("-- dump\n"), 0)
	e := newRunEnv(t, f)
	dbid := e.database(t, "main", "postgres", "18", "app-pw-QQ12", "")
	other := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, other, "admin")
	ctx := context.Background()

	expect := func(t *testing.T, q queued, code string) {
		t.Helper()
		if err := e.svc.Run(ctx, q.job); err != nil {
			t.Fatal(err)
		}
		if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != code {
			t.Fatalf("row: %+v, want failed %s", b, code)
		}
	}
	t.Run("a requester who is not the row's is refused", func(t *testing.T) {
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
		q.job.RequestedBy = uuid.NullUUID{UUID: other, Valid: true}
		expect(t, q, contracts.DbErrForbidden)
	})
	t.Run("a job without a requester cannot run a manual backup", func(t *testing.T) {
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
		q.job.RequestedBy = uuid.NullUUID{}
		expect(t, q, contracts.DbErrForbidden)
	})
	t.Run("a job for another project is refused", func(t *testing.T) {
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
		q.job.ProjectID = uuid.NullUUID{UUID: uuid.New(), Valid: true}
		expect(t, q, contracts.DbErrForbidden)
	})
	t.Run("a requester who lost the role is refused", func(t *testing.T) {
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.dev)
		expect(t, q, contracts.DbErrForbidden)
	})
	t.Run("a blocked requester is refused", func(t *testing.T) {
		testdb.Block(t, e.pool, other)
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &other)
		expect(t, q, contracts.DbErrForbidden)
	})
	if n := claimed(f); n != 0 {
		t.Errorf("a refused backup started %d helpers", n)
	}

	t.Run("the target must be enabled and tested, and the database ready", func(t *testing.T) {
		e.tested(t, false)
		expect(t, e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin), contracts.BackupErrTargetUntested)
		e.tested(t, true)
		if _, err := e.pool.Exec(ctx, `UPDATE project_backup_targets SET enabled=false WHERE project_id=$1`, e.proj); err != nil {
			t.Fatal(err)
		}
		expect(t, e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin), contracts.BackupErrNotConfigured)
		if _, err := e.pool.Exec(ctx, `UPDATE project_backup_targets SET enabled=true WHERE project_id=$1`, e.proj); err != nil {
			t.Fatal(err)
		}
		e.setStatus(t, dbid, "restarting")
		expect(t, e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin), contracts.BackupErrDbUnavailable)
		e.setStatus(t, dbid, "ready")
		if n := claimed(f); n != 0 {
			t.Errorf("%d helpers started for refused backups", n)
		}
	})

	t.Run("a backup is claimed once: a repeat of the job does nothing", func(t *testing.T) {
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
		if err := e.svc.Run(ctx, q.job); err != nil {
			t.Fatal(err)
		}
		keys := e.bucketKeys(t)
		if err := e.svc.Run(ctx, q.job); err != nil {
			t.Fatal(err)
		}
		if again := e.bucketKeys(t); len(again) != len(keys) || claimed(f) != 1 {
			t.Errorf("the repeat ran again: keys %v -> %v, helpers %d", keys, again, claimed(f))
		}
	})

	t.Run("a row stuck in running is failed as interrupted, never rerun", func(t *testing.T) {
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
		if _, err := e.pool.Exec(ctx, `UPDATE backups SET status='running', started_at=now() WHERE id=$1`, q.b.ID); err != nil {
			t.Fatal(err)
		}
		before := claimed(f)
		if err := e.svc.Run(ctx, q.job); err != nil {
			t.Fatal(err)
		}
		if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != contracts.BackupErrInterrupted || claimed(f) != before {
			t.Fatalf("row %+v, helpers %d -> %d", b, before, claimed(f))
		}
	})
}

// A developer asks for a backup through the real queue: the worker refuses the job
// before any handler runs, so no helper starts and the row stays queued.
func TestBackupRunDeveloperCannotTrigger(t *testing.T) {
	f := fakeDocker([]byte("-- dump\n"), 0)
	e := newRunEnv(t, f)
	dbid := e.database(t, "main", "postgres", "18", "app-pw-QQ12", "")
	e.workers(t)
	viewer := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, viewer, "viewer")
	for _, who := range []uuid.UUID{e.dev, viewer} {
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &who)
		r := waitJob(t, e.pool, q.job.ID, "failed")
		if r.Error != "forbidden" || r.Attempts != 1 {
			t.Errorf("job: %+v", r)
		}
		if b := e.row(t, q.b.ID); b.Status != "queued" {
			t.Errorf("the refused job changed the row: %+v", b)
		}
		if _, err := e.pool.Exec(context.Background(), `UPDATE backups SET status='failed', error_code='forbidden', finished_at=now() WHERE id=$1`, q.b.ID); err != nil {
			t.Fatal(err)
		}
	}
	if claimed(f) != 0 || len(e.bucketKeys(t)) != 0 {
		t.Error("a refused job started a helper or wrote an object")
	}
}

// Two backups at once run one after the other, and a third gives up with "busy".
func TestBackupRunOneAtATime(t *testing.T) {
	var mu sync.Mutex
	var spans [][2]time.Time
	f := &dockerx.Fake{OneShotStreamFunc: func(_ context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
		start := time.Now()
		_, _ = w.Write([]byte("-- dump\n"))
		time.Sleep(400 * time.Millisecond)
		mu.Lock()
		spans = append(spans, [2]time.Time{start, time.Now()})
		mu.Unlock()
		return 0, nil
	}}
	e := newRunEnv(t, f)
	d1 := e.database(t, "one", "postgres", "18", "pw-one-12345", "")
	d2 := e.database(t, "two", "postgres", "18", "pw-two-12345", "")
	q1 := e.backup(t, d1, "one", "postgres", "18", contracts.BackupManual, &e.admin)
	q2 := e.backup(t, d2, "two", "postgres", "18", contracts.BackupManual, &e.admin)
	var wg sync.WaitGroup
	for _, q := range []queued{q1, q2} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.svc.Run(context.Background(), q.job); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(spans) != 2 {
		t.Fatalf("%d runs", len(spans))
	}
	first, second := spans[0], spans[1]
	if second[0].Before(first[0]) {
		first, second = second, first
	}
	if second[0].Before(first[1]) {
		t.Errorf("the runs overlapped: %v-%v and %v-%v", first[0], first[1], second[0], second[1])
	}
	for _, q := range []queued{q1, q2} {
		if b := e.row(t, q.b.ID); b.Status != "done" {
			t.Errorf("row: %+v", b)
		}
	}

	t.Run("past the wait it ends busy", func(t *testing.T) {
		release, err := RunGate.Acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		e.svc.BusyWait = 150 * time.Millisecond
		defer func() { e.svc.BusyWait = 0 }()
		q := e.backup(t, d1, "one", "postgres", "18", contracts.BackupManual, &e.admin)
		start := time.Now()
		if err := e.svc.Run(context.Background(), q.job); err != nil {
			t.Fatal(err)
		}
		if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != contracts.BackupErrBusy || time.Since(start) > 5*time.Second {
			t.Fatalf("row %+v after %v", b, time.Since(start))
		}
	})
}

// A source that fails midway and a server that disappears: no object, no stray
// upload, a fixed code, and nothing left running.
func TestBackupRunAbort(t *testing.T) {
	t.Run("the S3 server stops mid-run: endpoint_unreachable", func(t *testing.T) {
		written := make(chan struct{})
		var once sync.Once
		var e *runEnv
		f := &dockerx.Fake{OneShotStreamFunc: func(ctx context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
			chunk := randBytes(1 << 20)
			for i := 0; i < 400; i++ {
				if _, err := w.Write(chunk); err != nil {
					return 0, err
				}
				if i == 24 {
					once.Do(func() { close(written) })
				}
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-time.After(5 * time.Millisecond):
				}
			}
			return 0, nil
		}}
		e = newRunEnv(t, f)
		dbid := e.database(t, "main", "postgres", "18", "app-pw-QQ12", "")
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
		go func() {
			<-written
			_ = exec.Command("docker", "stop", "-t", "0", e.srv.Name).Run()
		}()
		before := runtime.NumGoroutine()
		if err := e.svc.Run(context.Background(), q.job); err != nil {
			t.Fatal(err)
		}
		b := e.row(t, q.b.ID)
		if b.Status != "failed" || b.Code != contracts.BackupErrEndpointUnreachable || b.Key != "" {
			t.Fatalf("row: %+v", b)
		}
		time.Sleep(300 * time.Millisecond)
		if after := runtime.NumGoroutine(); after > before+3 {
			t.Errorf("goroutines: %d -> %d", before, after)
		}
	})

	t.Run("the run is cancelled: interrupted, no object, no stray upload", func(t *testing.T) {
		started := make(chan struct{})
		f := &dockerx.Fake{OneShotStreamFunc: func(ctx context.Context, _ dockerx.FakeOneShot, w io.Writer) (int, error) {
			chunk := randBytes(1 << 20)
			for i := 0; ; i++ {
				if _, err := w.Write(chunk); err != nil {
					return 0, err
				}
				if i == 20 {
					close(started)
				}
				select {
				case <-ctx.Done():
					return 0, ctx.Err()
				case <-time.After(5 * time.Millisecond):
				}
			}
		}}
		e := newRunEnv(t, f)
		dbid := e.database(t, "main", "postgres", "18", "app-pw-QQ12", "")
		q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
		ctx, cancel := context.WithCancel(context.Background())
		go func() { <-started; cancel() }()
		if err := e.svc.Run(ctx, q.job); err != nil {
			t.Fatal(err)
		}
		if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != contracts.BackupErrInterrupted || b.Key != "" {
			t.Fatalf("row: %+v", b)
		}
		if k := e.bucketKeys(t); len(k) != 0 {
			t.Errorf("objects: %v", k)
		}
		e.noStrayUploads(t)
	})
}

// A wrong bucket secret: the run fails with a fixed code and no log line carries a secret.
func TestBackupRunLogsHoldNoSecretOnFailure(t *testing.T) {
	f := fakeDocker(append([]byte("-- dump\n"), randBytes(1000)...), 0)
	e := newRunEnv(t, f)
	dbPw := "db-password-" + hex.EncodeToString(randBytes(6))
	dbid := e.database(t, "main", "postgres", "18", dbPw, "")
	wrong := "the-wrong-secret-0123456789ABC"
	creds := fmt.Sprintf(`{"access_key_id":%q,"secret_access_key":%q}`, e.srv.AccessKey, wrong)
	sealed, _ := secrets.Seal(e.kp.Public(), []byte(creds))
	if _, err := e.pool.Exec(context.Background(), `UPDATE project_backup_targets SET sealed_credentials=$2 WHERE project_id=$1`, e.proj, sealed); err != nil {
		t.Fatal(err)
	}
	q := e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
	if err := e.svc.Run(context.Background(), q.job); err != nil {
		t.Fatal(err)
	}
	if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != contracts.BackupErrAuthFailed {
		t.Fatalf("row: %+v", b)
	}
	out := e.logs.String()
	for _, leak := range []string{wrong, e.srv.SecretKey, e.srv.AccessKey, e.age, dbPw} {
		if strings.Contains(out, leak) {
			t.Errorf("the log holds %q", leak[:6])
		}
	}
	if !strings.Contains(out, "backup failed") {
		t.Error("nothing was logged")
	}
	if len(f.OneShotStreamCalls) == 1 && strings.Contains(string(f.OneShotStreamCalls[0].Stdin), wrong) {
		t.Error("the bucket secret went to the helper")
	}
}

// ---- retention ------------------------------------------------------------------

func TestBackupPruneJob(t *testing.T) {
	e := newRunEnv(t, fakeDocker(nil, 0))
	ctx := context.Background()
	dbid := e.database(t, "main", "postgres", "18", "app-pw-QQ12", "")
	otherDB := e.database(t, "other", "postgres", "18", "app-pw-QQ13", "")
	st := e.srv.store(t, testBucket)
	base := time.Now().UTC().Add(-100 * 24 * time.Hour)

	put := func(key string) {
		t.Helper()
		if _, err := st.Put(ctx, key, strings.NewReader("x"), nil); err != nil {
			t.Fatal(err)
		}
	}
	insert := func(database uuid.UUID, slug, kind string, i int, status string) uuid.UUID {
		t.Helper()
		key := fmt.Sprintf("modulo/pa/%s/%s/%03d.sql.gz.age", slug, kind, i)
		var id uuid.UUID
		at := base.Add(time.Duration(i) * time.Hour)
		err := e.pool.QueryRow(ctx, `INSERT INTO backups (project_id, database_id, database_slug, database_kind, kind, status, object_key, size_bytes, sha256,
			recipient_fingerprint, created_at, finished_at) VALUES ($1,$2,$3,'postgres',$4,$5,$6,1,decode(repeat('ab',32),'hex'),'aaaaaaaaaaaa',$7,$7) RETURNING id`,
			e.proj, database, slug, kind, status, key, at).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		if status == "done" {
			put(key)
		}
		return id
	}
	ids := map[string][]uuid.UUID{}
	for i := 0; i < 12; i++ {
		ids["daily"] = append(ids["daily"], insert(dbid, "main", "daily", i, "done"))
	}
	for i := 0; i < 6; i++ {
		ids["weekly"] = append(ids["weekly"], insert(dbid, "main", "weekly", i, "done"))
	}
	for i := 0; i < 5; i++ {
		ids["manual"] = append(ids["manual"], insert(dbid, "main", "manual", i, "done"))
	}
	for i := 0; i < 2; i++ {
		ids["final"] = append(ids["final"], insert(dbid, "main", "final", i, "done"))
	}
	other := insert(otherDB, "other", "daily", 0, "done") // another database's backup is never touched
	failedOld := insert(dbid, "main", "daily", 50, "failed")
	if _, err := e.pool.Exec(ctx, `UPDATE backups SET object_key=NULL, size_bytes=NULL, sha256=NULL, recipient_fingerprint=NULL, finished_at=now()-interval '45 days' WHERE id=$1`, failedOld); err != nil {
		t.Fatal(err)
	}
	failedNew := insert(dbid, "main", "daily", 51, "failed")
	if _, err := e.pool.Exec(ctx, `UPDATE backups SET object_key=NULL, size_bytes=NULL, sha256=NULL, recipient_fingerprint=NULL, finished_at=now()-interval '2 days' WHERE id=$1`, failedNew); err != nil {
		t.Fatal(err)
	}
	put("modulo/pa/main/daily/not-in-any-row.sql.gz.age") // an object no row names

	pl := fmt.Sprintf(`{"database_id":%q}`, dbid)
	job := db.Job{ID: 1, Type: "backup_prune", Payload: []byte(pl), ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}}
	if err := e.svc.Prune(ctx, job); err != nil {
		t.Fatal(err)
	}

	statusOf := func(id uuid.UUID) string { return e.row(t, id).Status }
	count := func(kind, status string) int {
		n := 0
		for _, id := range ids[kind] {
			if statusOf(id) == status {
				n++
			}
		}
		return n
	}
	if count("daily", "done") != 7 || count("daily", "pruned") != 5 {
		t.Errorf("daily: %d done, %d pruned", count("daily", "done"), count("daily", "pruned"))
	}
	if count("weekly", "done") != 4 || count("weekly", "pruned") != 2 {
		t.Errorf("weekly: %d done, %d pruned", count("weekly", "done"), count("weekly", "pruned"))
	}
	if count("manual", "done") != 3 || count("manual", "pruned") != 2 {
		t.Errorf("manual: %d done, %d pruned", count("manual", "done"), count("manual", "pruned"))
	}
	if count("final", "done") != 2 {
		t.Errorf("final backups were touched: %d done", count("final", "done"))
	}
	if statusOf(other) != "done" {
		t.Error("another database's backup was pruned")
	}
	// The oldest are the ones that went; the objects follow the rows.
	keys := map[string]bool{}
	for _, k := range e.bucketKeys(t) {
		keys[k] = true
	}
	for kind, list := range ids {
		for _, id := range list {
			r := e.row(t, id)
			if has := keys[r.Key]; has != (r.Status == "done") {
				t.Errorf("%s %s: status %s but object present = %v", kind, r.Key, r.Status, has)
			}
		}
	}
	if !keys["modulo/pa/main/daily/not-in-any-row.sql.gz.age"] || !keys["modulo/pa/other/daily/000.sql.gz.age"] {
		t.Error("an object outside this database's rows was deleted")
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM backups WHERE id=$1`, failedOld); n != 0 {
		t.Error("a failed row older than 30 days is still there")
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM backups WHERE id=$1`, failedNew); n != 1 {
		t.Error("a recent failed row was removed")
	}
	// A second pass changes nothing.
	if err := e.svc.Prune(ctx, job); err != nil {
		t.Fatal(err)
	}
	if count("daily", "done") != 7 || len(e.bucketKeys(t)) != len(keys) {
		t.Error("the second pass deleted more")
	}
}

// ---- the schedule -----------------------------------------------------------------

func TestProjectScheduleSource(t *testing.T) {
	e := newRunEnv(t, fakeDocker(nil, 0))
	ctx := context.Background()
	d1 := e.database(t, "main", "postgres", "18", "pw-main-12345", "")
	d2 := e.database(t, "cache", "redis", "8", "pw-cache-1234", "admin-pw-9999")
	src := e.svc.ProjectSource()

	slotOf := func(id uuid.UUID, day time.Time) time.Time { return DatabaseSlot(day, id.String()) }
	// A Wednesday at 23:50 UTC: every slot of the 20:30 window has passed.
	wed := time.Date(2026, 12, 9, 23, 50, 0, 0, time.UTC)
	jobsOf := func(id uuid.UUID) []int64 {
		rows, err := e.pool.Query(ctx, `SELECT j.id FROM jobs j JOIN backups b ON b.id = (j.payload->>'backup_id')::uuid WHERE j.type='backup_run' AND b.database_id=$1 ORDER BY j.id`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var id int64
			_ = rows.Scan(&id)
			out = append(out, id)
		}
		return out
	}
	count := func(now time.Time) int {
		t.Helper()
		n, err := src.Enqueue(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	t.Run("a ready Postgres database is due once its slot has passed; Redis only when asked", func(t *testing.T) {
		if n := count(wed); n != 1 {
			t.Fatalf("queued %d, want 1 (the Postgres database)", n)
		}
		if len(jobsOf(d1)) != 1 || len(jobsOf(d2)) != 0 {
			t.Fatalf("jobs: pg %d, redis %d", len(jobsOf(d1)), len(jobsOf(d2)))
		}
		var kind, status string
		var req *uuid.UUID
		if err := e.pool.QueryRow(ctx, `SELECT kind, status, requested_by FROM backups WHERE database_id=$1`, d1).Scan(&kind, &status, &req); err != nil {
			t.Fatal(err)
		}
		if kind != "daily" || status != "queued" || req != nil {
			t.Errorf("row: %s %s %v", kind, status, req)
		}
		var j struct {
			Requester *uuid.UUID
			Project   *uuid.UUID
		}
		if err := e.pool.QueryRow(ctx, `SELECT requested_by, project_id FROM jobs WHERE id=$1`, jobsOf(d1)[0]).Scan(&j.Requester, &j.Project); err != nil {
			t.Fatal(err)
		}
		if j.Requester != nil || j.Project == nil || *j.Project != e.proj {
			t.Errorf("job: %+v", j)
		}
		if n := count(wed.Add(5 * time.Minute)); n != 0 {
			t.Errorf("a second tick queued %d", n)
		}
		if _, err := e.pool.Exec(ctx, `UPDATE project_backup_targets SET include_redis=true WHERE project_id=$1`, e.proj); err != nil {
			t.Fatal(err)
		}
		if n := count(wed.Add(10 * time.Minute)); n != 1 || len(jobsOf(d2)) != 1 {
			t.Errorf("redis: queued %d", n)
		}
	})

	finish := func(id uuid.UUID, status string, at time.Time) {
		t.Helper()
		extra := ""
		if status == "done" {
			extra = `, object_key='k', size_bytes=1, sha256=decode(repeat('ab',32),'hex')`
		}
		if _, err := e.pool.Exec(ctx, `UPDATE backups SET status=$2, finished_at=$3, error_code=CASE WHEN $2='failed' THEN 'dump_failed' END`+extra+` WHERE database_id=$1 AND status IN ('queued','running')`, id, status, at); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("a done backup since the slot ends it; the next day's slot is due again", func(t *testing.T) {
		finish(d1, "done", wed.Add(-time.Minute))
		finish(d2, "done", wed.Add(-time.Minute))
		if n := count(wed.Add(time.Hour)); n != 0 {
			t.Fatalf("queued %d after a done backup", n)
		}
		thu := wed.Add(24 * time.Hour)
		if n := count(thu); n != 2 {
			t.Fatalf("next day queued %d, want 2", n)
		}
		finish(d1, "done", thu)
		finish(d2, "done", thu)
	})

	t.Run("a failed run is retried after an hour, three times, then it waits for tomorrow", func(t *testing.T) {
		day := wed.Add(2 * 24 * time.Hour) // Friday
		// Each database has its own hashed slot in the window (ids are random), so
		// start a minute after the later of the two: both are due, whatever the ids.
		slot := slotOf(d1, day)
		if s2 := slotOf(d2, day); s2.After(slot) {
			slot = s2
		}
		now := slot.Add(time.Minute)
		if n := count(now); n != 2 {
			t.Fatalf("queued %d, want 2", n)
		}
		finish(d2, "done", now)
		for retry := 0; retry < 3; retry++ {
			finish(d1, "failed", now)
			if n := count(now.Add(30 * time.Minute)); n != 0 {
				t.Fatalf("retry %d: queued %d within the hour", retry, n)
			}
			now = now.Add(61 * time.Minute)
			if n := count(now); n != 1 {
				t.Fatalf("retry %d: queued %d after an hour", retry, n)
			}
		}
		finish(d1, "failed", now)
		if n := count(now.Add(5 * time.Hour)); n != 0 {
			t.Fatalf("a fourth retry was queued (%d)", n)
		}
		sat := day.Add(24 * time.Hour)
		if n := count(sat); n != 2 {
			t.Fatalf("the next day queued %d, want 2", n)
		}
		finish(d1, "done", sat)
		finish(d2, "done", sat)
	})

	t.Run("Sunday's backup is weekly", func(t *testing.T) {
		sun := time.Date(2026, 12, 13, 23, 50, 0, 0, time.UTC) // a Sunday
		if n := count(sun); n != 2 {
			t.Fatalf("queued %d", n)
		}
		var kind string
		if err := e.pool.QueryRow(ctx, `SELECT kind FROM backups WHERE database_id=$1 AND status='queued'`, d1).Scan(&kind); err != nil || kind != "weekly" {
			t.Errorf("kind %q %v", kind, err)
		}
		finish(d1, "done", sun)
		finish(d2, "done", sun)
	})

	t.Run("catch-up after downtime queues one backup per database, not one per missed day", func(t *testing.T) {
		later := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		if n := count(later); n != 2 {
			t.Fatalf("queued %d", n)
		}
		if n := count(later.Add(5 * time.Minute)); n != 0 {
			t.Fatalf("a second tick queued %d", n)
		}
		finish(d1, "done", later)
		finish(d2, "done", later)
	})

	t.Run("a disabled or untested target, or a database that is not ready, queues nothing", func(t *testing.T) {
		next := time.Date(2026, 12, 22, 23, 50, 0, 0, time.UTC)
		for _, change := range []string{
			`UPDATE project_backup_targets SET enabled=false`, `UPDATE project_backup_targets SET enabled=true, test_ok=false`,
			`UPDATE project_backup_targets SET test_ok=NULL, tested_at=NULL, test_error_code=NULL`,
		} {
			if _, err := e.pool.Exec(ctx, change); err != nil {
				t.Fatal(err)
			}
			if n := count(next); n != 0 {
				t.Fatalf("%s: queued %d", change, n)
			}
		}
		e.tested(t, true)
		if _, err := e.pool.Exec(ctx, `UPDATE project_backup_targets SET enabled=true; UPDATE databases SET status='restarting' WHERE kind='postgres'`); err != nil {
			t.Fatal(err)
		}
		if n := count(next); n != 1 { // only the Redis one
			t.Fatalf("queued %d, want only the ready Redis database", n)
		}
	})

	t.Run("it runs from the Schedule tick when registered", func(t *testing.T) {
		if _, err := e.pool.Exec(ctx, `UPDATE databases SET status='ready'; DELETE FROM backups WHERE status='queued'`); err != nil {
			t.Fatal(err)
		}
		s := &Schedule{Q: e.svc.DB, Log: e.svc.Log}
		s.Register(e.svc.ProjectSource())
		if n := s.Tick(ctx, time.Date(2026, 12, 25, 23, 50, 0, 0, time.UTC)); n != 2 {
			t.Fatalf("the tick queued %d", n)
		}
	})
}

// ---- Redis, real Docker ------------------------------------------------

func redisCLI(t *testing.T, container, pw string, args ...string) string {
	t.Helper()
	full := append([]string{"exec", container, "redis-cli", "--no-auth-warning", "--user", "modulo_admin", "--pass", pw}, args...)
	return dockerCLI(t, "", full...)
}

func TestBackupRunRealRedis(t *testing.T) {
	for _, version := range []string{"7", "8"} {
		t.Run("redis "+version, func(t *testing.T) {
			img, err := dbmgr.ImageFor("redis", version)
			if err != nil {
				t.Fatal(err)
			}
			dk := realDocker(t, img.Ref)
			e := newRunEnv(t, dk)
			network := projectNetwork(t, e.proj)
			adminPw := "redis-admin-" + hex.EncodeToString(randBytes(6))
			rd := startContainer(t, "test-rd-", "--network", network, "--network-alias", "cache", img.Ref,
				"redis-server", "--user", "default", "off", "--user", "modulo_admin", "on", ">"+adminPw, "~*", "&*", "+@all", "--save", "", "--enable-debug-command", "yes")
			deadline := time.Now().Add(30 * time.Second)
			for !strings.Contains(redisCLIQuiet(rd, adminPw, "PING"), "PONG") {
				if time.Now().After(deadline) {
					t.Fatal("redis did not start")
				}
				time.Sleep(300 * time.Millisecond)
			}
			dbid := e.database(t, "cache", "redis", "8", "app-redis-pw-1", adminPw)
			// The row's version is what picks the image; use the one that is running.
			if _, err := e.pool.Exec(context.Background(), `UPDATE databases SET version=$2, image_ref=$3 WHERE id=$1`, dbid, version, img.Ref); err != nil {
				t.Fatal(err)
			}
			if _, err := e.pool.Exec(context.Background(), `UPDATE project_backup_targets SET include_redis=true WHERE project_id=$1`, e.proj); err != nil {
				t.Fatal(err)
			}
			e.workers(t)

			// Empty: skipped with a recorded reason, no object.
			q := e.backup(t, dbid, "cache", "redis", version, contracts.BackupManual, &e.admin)
			waitJob(t, e.pool, q.job.ID, "succeeded")
			if b := e.row(t, q.b.ID); b.Status != "failed" || b.Code != contracts.BackupErrEmpty || b.Key != "" {
				t.Fatalf("empty redis: %+v", b)
			}

			// 5000 keys, a hash and a long value.
			redisCLI(t, rd, adminPw, "DEBUG", "POPULATE", "5000", "key", "64")
			redisCLI(t, rd, adminPw, "HSET", "h", "a", "1", "b", "2")
			redisCLI(t, rd, adminPw, "SET", "long", strings.Repeat("v", 100_000))
			want := redisCLI(t, rd, adminPw, "DBSIZE")

			q = e.backup(t, dbid, "cache", "redis", version, contracts.BackupManual, &e.admin)
			waitJob(t, e.pool, q.job.ID, "succeeded")
			b := e.row(t, q.b.ID)
			if b.Status != "done" || !strings.HasSuffix(b.Key, ".rdb.age") {
				t.Fatalf("row: %+v", b)
			}
			obj := e.object(t, b.Key)
			id, _ := ParseIdentity(e.age)
			dr, err := DecryptFrom(bytes.NewReader(obj), id)
			if err != nil {
				t.Fatal(err)
			}
			rdb, err := io.ReadAll(dr)
			if err != nil || !bytes.HasPrefix(rdb, []byte("REDIS")) {
				t.Fatalf("not an RDB: %v %.10q", err, rdb)
			}
			if bytes.HasSuffix(rdb, bytes.Repeat([]byte("0"), 8)) && len(rdb) > 40 && isHex(rdb[len(rdb)-RedisEOFMarkerLen:]) {
				t.Error("the 40 byte EOF marker is still on the file")
			}

			// Restore it into a fresh server of the SAME major (Redis 8 refuses a file with the marker).
			dir := t.TempDir()
			if err := os.Chmod(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "dump.rdb"), rdb, 0o666); err != nil {
				t.Fatal(err)
			}
			restored := startContainer(t, "test-rr-", "-v", dir+":/data", img.Ref, "redis-server", "--dir", "/data", "--dbfilename", "dump.rdb", "--save", "")
			var got string
			for i := 0; i < 40; i++ {
				got = strings.TrimSpace(redisCLIQuiet(restored, "", "DBSIZE"))
				if got == want {
					break
				}
				time.Sleep(300 * time.Millisecond)
			}
			if got != want {
				logs, _ := exec.Command("docker", "logs", "--tail", "15", restored).CombinedOutput()
				t.Fatalf("restored %q keys, want %s\n%s", got, want, logs)
			}
			if v := redisCLIQuiet(restored, "", "HGET", "h", "b"); strings.TrimSpace(v) != "2" {
				t.Errorf("hash value %q", v)
			}
			if strings.Contains(e.logs.String(), adminPw) {
				t.Error("the admin password is in the log")
			}
		})
	}
}

func isHex(b []byte) bool {
	for _, c := range b {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// redisCLIQuiet never fails the test: it is used for polling.
func redisCLIQuiet(container, pw string, args ...string) string {
	cmd := []string{"exec", container, "redis-cli", "--no-auth-warning"}
	if pw != "" {
		cmd = append(cmd, "--user", "modulo_admin", "--pass", pw)
	}
	out, _ := exec.Command("docker", append(cmd, args...)...).CombinedOutput()
	return string(out)
}

// ---- memory, opt in -----------------------------------------------------

// A 500 MiB table: the agent's heap stays near its start while the run streams it.
// Opt in with MODULO_BIG_TEST=1 (it takes a few minutes and a lot of disk I/O, and
// the race detector's own overhead would swamp the number: run it without -race).
func TestBackupRunMemory(t *testing.T) {
	if os.Getenv("MODULO_BIG_TEST") == "" {
		t.Skip("set MODULO_BIG_TEST=1 to run the 500 MiB memory test")
	}
	img, _ := dbmgr.ImageFor("postgres", "18")
	dk := realDocker(t, img.Ref)
	e := newRunEnv(t, dk)
	network := projectNetwork(t, e.proj)
	appPw := "app-password-" + hex.EncodeToString(randBytes(6))
	pg := realPg(t, img.Ref, network, "big-pg", appPw)
	psql(t, pg, "app", "app", `CREATE EXTENSION pgcrypto`, appPw)
	psql(t, pg, "app", "app", `CREATE TABLE big (id int, v text)`, appPw)
	psql(t, pg, "app", "app", `INSERT INTO big SELECT g, (SELECT string_agg(encode(gen_random_bytes(1024),'hex'), '') FROM generate_series(1, 64)) FROM generate_series(1, 4000) g`, appPw)
	dbid := e.database(t, "big-pg", "postgres", "18", appPw, "")
	q := e.backup(t, dbid, "big-pg", "postgres", "18", contracts.BackupManual, &e.admin)

	rss := func() int64 {
		b, _ := os.ReadFile("/proc/self/status")
		for _, l := range strings.Split(string(b), "\n") {
			var kb int64
			if _, err := fmt.Sscanf(l, "VmRSS: %d kB", &kb); err == nil {
				return kb << 10
			}
		}
		return 0
	}
	runtime.GC()
	start, peak := rss(), int64(0)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				if r := rss(); r > peak {
					peak = r
				}
			}
		}
	}()
	err := e.svc.Run(context.Background(), q.job)
	close(stop)
	<-done
	if err != nil {
		t.Fatal(err)
	}
	b := e.row(t, q.b.ID)
	if b.Status != "done" {
		t.Fatalf("row: %+v", b)
	}
	t.Logf("object %d MiB, RSS start %d MiB, peak %d MiB", b.Size>>20, start>>20, peak>>20)
	if grew := peak - start; grew > 80<<20 {
		t.Errorf("the agent grew by %d MiB (limit 80)", grew>>20)
	}
}

// noLock is a locker for one agent in a test.
type noLock struct{}

func (noLock) Lock(context.Context, string) (func(), error) { return func() {}, nil }
