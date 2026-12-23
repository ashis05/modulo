//go:build integration

package backup

import (
	"context"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// A database delete takes a final backup first, against a real Postgres
// container, a real S3 server (the TLS MinIO of the S3 tests) and the real
// dbmgr.HandleDelete.

// stopHook is the real Docker with a callback just before every Stop: the test
// uses it to prove what exists in the bucket at the moment the container stops.
type stopHook struct {
	dockerx.Docker
	mu     sync.Mutex
	before func(name string)
	events []string
}

func (s *stopHook) Stop(ctx context.Context, name string, d time.Duration) error {
	s.mu.Lock()
	s.events = append(s.events, "stop")
	s.mu.Unlock()
	if s.before != nil {
		s.before(name)
	}
	return s.Docker.Stop(ctx, name, d)
}

type memLocker struct{ mu sync.Mutex }

func (l *memLocker) Lock(context.Context, string) (func(), error) {
	l.mu.Lock()
	return l.mu.Unlock, nil
}

// delEnv is a runEnv with an owner and a dbmgr service wired to the backup service.
type delEnv struct {
	*runEnv
	owner uuid.UUID
	hook  *stopHook
	dbm   *dbmgr.Service
}

func newDelEnv(t *testing.T, dk dockerx.Docker) *delEnv {
	t.Helper()
	hook := &stopHook{Docker: dk}
	e := &delEnv{runEnv: newRunEnv(t, hook), hook: hook}
	e.owner = testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, e.owner, "owner")
	e.dbm = &dbmgr.Service{
		Store: e.svc.DB, Docker: hook, Locker: &memLocker{}, Traefik: "test-no-such-traefik",
		Log: e.svc.Log, Final: e.svc,
	}
	return e
}

// markDeleting plays the panel: the row 'deleting', pointing at a real container
// and a labelled volume, and the database_delete job's payload.
func (e *delEnv) markDeleting(t *testing.T, dbid uuid.UUID) {
	t.Helper()
	e.setStatus(t, dbid, "deleting")
}

// resources makes the labelled data volume and returns the names the row derives
// from its id: the container and volume the delete will remove. The test starts
// its own container under that name (names are unique per random row id).
func (e *delEnv) resources(t *testing.T, dbid uuid.UUID) (container, volume string) {
	t.Helper()
	d, err := e.svc.DB.GetDatabase(context.Background(), dbid)
	if err != nil {
		t.Fatal(err)
	}
	container, volume = d.ContainerName.String, d.VolumeName.String
	dockerCLI(t, "", "volume", "create", "--label", contracts.LabelDatabase+"="+dbid.String(), volume)
	t.Cleanup(func() { _ = exec.Command("docker", "volume", "rm", "-f", volume).Run() })
	return container, volume
}

// realPgNamed is realPg under an exact container name.
func realPgNamed(t *testing.T, image, network, host, appPw, name string) string {
	t.Helper()
	dockerCLI(t, "", "run", "-d", "--name", name, "--network", network, "--network-alias", host,
		"-e", "POSTGRES_USER=modulo_admin", "-e", "POSTGRES_PASSWORD=adminpw", "-e", "POSTGRES_DB=postgres", image)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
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

func (e *delEnv) deleteJob(dbid uuid.UUID, skip bool, requester uuid.UUID) db.Job {
	p := contracts.DatabaseDeletePayload{DatabaseID: dbid.String()}
	if skip {
		p.FinalBackup = contracts.FinalBackupSkip
	}
	pl := fmt.Sprintf(`{"database_id":%q}`, p.DatabaseID)
	if skip {
		pl = fmt.Sprintf(`{"database_id":%q,"final_backup":"skip"}`, p.DatabaseID)
	}
	return db.Job{ID: 1, Type: "database_delete", Payload: []byte(pl),
		ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: requester, Valid: true}}
}

func containerRunning(name string) bool {
	out, err := exec.Command("docker", "inspect", "-f", "{{.State.Running}}", name).Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

func containerExists(name string) bool { return exec.Command("docker", "inspect", name).Run() == nil }

func volumeExists(name string) bool {
	return exec.Command("docker", "volume", "inspect", name).Run() == nil
}

func (e *delEnv) auditMeta(t *testing.T, action string) string {
	t.Helper()
	var meta string
	if err := e.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(metadata::text, ' '), '') FROM audit_log WHERE action=$1`, action).Scan(&meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

func finalRows(t *testing.T, e *delEnv, dbid uuid.UUID) []string {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT id::text FROM backups WHERE database_id=$1 AND kind='final' ORDER BY created_at`, dbid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

func TestFinalBackupDeleteReal(t *testing.T) {
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	dk := realDocker(t, img.Ref)
	e := newDelEnv(t, dk)
	network := projectNetwork(t, e.proj)
	appPw := "app-password-" + hex.EncodeToString(randBytes(6))
	canary := "CANARY-" + hex.EncodeToString(randBytes(24))
	dbid := e.database(t, "main-pg", "postgres", "18", appPw, "")
	name, vol := e.resources(t, dbid)
	pg := realPgNamed(t, img.Ref, network, "main-pg", appPw, name)
	psqlStdin(t, pg, "app", "app", appPw, []byte(strings.ReplaceAll(seedSQL, "@CANARY@", canary)))
	want := psql(t, pg, "app", "app", checksumsSQL, appPw)
	e.markDeleting(t, dbid)

	var atStop struct {
		keys    []string
		running bool
		status  string
		kind    string
	}
	e.hook.before = func(name string) {
		atStop.keys = e.bucketKeys(t)
		atStop.running = containerRunning(name)
		_ = e.pool.QueryRow(context.Background(), `SELECT status, kind FROM backups WHERE database_id=$1`, dbid).Scan(&atStop.status, &atStop.kind)
	}

	if err := e.dbm.HandleDelete(context.Background(), e.deleteJob(dbid, false, e.owner)); err != nil {
		t.Fatalf("delete: %v", err)
	}

	t.Run("the final object existed, done, before the container stopped", func(t *testing.T) {
		if !atStop.running {
			t.Error("the container was already stopped when the backup finished")
		}
		if atStop.status != "done" || atStop.kind != "final" || len(atStop.keys) != 1 || !strings.Contains(atStop.keys[0], "/main-pg/final/") {
			t.Fatalf("at the moment of Stop: %+v", atStop)
		}
	})

	t.Run("the container, volume and database row are gone; the backup row stays", func(t *testing.T) {
		if containerExists(pg) || volumeExists(vol) {
			t.Error("container or volume left")
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM databases WHERE id=$1`, dbid); n != 0 {
			t.Error("database row left")
		}
		ids := finalRows(t, e, dbid)
		if len(ids) != 1 {
			t.Fatalf("final rows: %v", ids)
		}
		b := e.row(t, uuid.MustParse(ids[0]))
		if b.Status != "done" || b.Key != atStop.keys[0] {
			t.Fatalf("row: %+v", b)
		}
		// What the restore list needs: the row names the deleted database by slug and has no live database.
		var slug string
		var live bool
		if err := e.pool.QueryRow(context.Background(), `SELECT b.database_slug, EXISTS (SELECT 1 FROM databases d WHERE d.id = b.database_id)
			FROM backups b WHERE b.id=$1`, ids[0]).Scan(&slug, &live); err != nil || slug != "main-pg" || live {
			t.Fatalf("slug=%q live=%v err=%v", slug, live, err)
		}
	})

	t.Run("the object decrypts and restores into a fresh Postgres", func(t *testing.T) {
		obj := e.object(t, atStop.keys[0])
		if strings.Contains(string(obj), canary) {
			t.Fatal("plaintext in the object")
		}
		sqlText := e.plain(t, obj)
		// The delete removed the project's network (nothing else used it).
		scratchNet := "test-scratch-" + hex.EncodeToString(randBytes(4))
		dockerCLI(t, "", "network", "create", scratchNet)
		t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", scratchNet).Run() })
		scratch := realPg(t, img.Ref, scratchNet, "scratch-pg", "scratch-pw")
		psql(t, scratch, "modulo_admin", "postgres", "CREATE DATABASE restored", "adminpw")
		psqlStdin(t, scratch, "modulo_admin", "restored", "adminpw", sqlText)
		got := psql(t, scratch, "modulo_admin", "restored", checksumsSQL, "adminpw")
		if want == "" || got != want {
			t.Fatalf("restored data differs\nwant:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("the audit says a final backup was taken and the bucket is untouched", func(t *testing.T) {
		meta := e.auditMeta(t, "database.deleted")
		if !strings.Contains(meta, `"final_backup": "taken"`) || !strings.Contains(meta, `"bucket_objects": "kept"`) {
			t.Fatalf("audit: %s", meta)
		}
		for _, leak := range []string{appPw, canary, e.age, e.srv.SecretKey} {
			if strings.Contains(meta, leak) || strings.Contains(e.logs.String(), leak) {
				t.Errorf("a secret reached the audit or the log: %.6s", leak)
			}
		}
	})
}

func TestFinalBackupTargetDownBlocksThenOverride(t *testing.T) {
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	dk := realDocker(t, img.Ref)
	e := newDelEnv(t, dk)
	network := projectNetwork(t, e.proj)
	appPw := "app-password-" + hex.EncodeToString(randBytes(6))
	dbid := e.database(t, "main-pg", "postgres", "18", appPw, "")
	name, vol := e.resources(t, dbid)
	pg := realPgNamed(t, img.Ref, network, "main-pg", appPw, name)
	psqlStdin(t, pg, "app", "app", appPw, []byte(strings.ReplaceAll(seedSQL, "@CANARY@", "x")))
	e.markDeleting(t, dbid)

	// The bucket goes away.
	_ = exec.Command("docker", "stop", "-t", "0", e.srv.Name).Run()

	err = e.dbm.HandleDelete(context.Background(), e.deleteJob(dbid, false, e.owner))
	if err == nil || !queue.IsPermanent(err) {
		t.Fatalf("want a permanent failure, got %v", err)
	}
	if !containerRunning(pg) || !volumeExists(vol) || len(e.hook.events) != 0 {
		t.Fatalf("a blocked delete touched the container: running=%v volume=%v events=%v", containerRunning(pg), volumeExists(vol), e.hook.events)
	}
	var status, code string
	if err := e.pool.QueryRow(context.Background(), `SELECT status, coalesce(delete_blocked_code,'') FROM databases WHERE id=$1`, dbid).Scan(&status, &code); err != nil {
		t.Fatal(err)
	}
	if status != "ready" || code != contracts.BackupErrEndpointUnreachable {
		t.Fatalf("row: %s %s", status, code)
	}
	if meta := e.auditMeta(t, "database.delete_blocked"); !strings.Contains(meta, "endpoint_unreachable") {
		t.Fatalf("audit: %q", meta)
	}
	ids := finalRows(t, e, dbid)
	if len(ids) != 1 {
		t.Fatalf("final rows: %v", ids)
	}
	if b := e.row(t, uuid.MustParse(ids[0])); b.Status != "failed" || b.Code != contracts.BackupErrEndpointUnreachable {
		t.Fatalf("the final row: %+v", b)
	}

	t.Run("a retry without skip is blocked again, with no stray open backup", func(t *testing.T) {
		e.markDeleting(t, dbid)
		if err := e.dbm.HandleDelete(context.Background(), e.deleteJob(dbid, false, e.owner)); err == nil || !queue.IsPermanent(err) {
			t.Fatalf("got %v", err)
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM backups WHERE database_id=$1 AND status IN ('queued','running')`, dbid); n != 0 {
			t.Errorf("%d open backups", n)
		}
		if !containerRunning(pg) {
			t.Fatal("the container stopped")
		}
	})

	t.Run("a member without the role cannot skip", func(t *testing.T) {
		e.markDeleting(t, dbid)
		err := e.dbm.HandleDelete(context.Background(), e.deleteJob(dbid, true, e.admin)) // admin: backup.manage yes, database.delete no
		if err == nil || !queue.IsPermanent(err) || !containerRunning(pg) {
			t.Fatalf("got %v", err)
		}
		dev := e.dev
		if err := e.dbm.HandleDelete(context.Background(), e.deleteJob(dbid, true, dev)); err == nil || !queue.IsPermanent(err) || !containerRunning(pg) {
			t.Fatalf("developer: %v", err)
		}
	})

	t.Run("the owner's skip deletes without a backup", func(t *testing.T) {
		e.markDeleting(t, dbid)
		if err := e.dbm.HandleDelete(context.Background(), e.deleteJob(dbid, true, e.owner)); err != nil {
			t.Fatal(err)
		}
		if containerExists(pg) || volumeExists(vol) {
			t.Error("container or volume left")
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM databases WHERE id=$1`, dbid); n != 0 {
			t.Error("database row left")
		}
		if meta := e.auditMeta(t, "database.deleted"); !strings.Contains(meta, `"final_backup": "skipped"`) {
			t.Fatalf("audit: %q", meta)
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM backups WHERE database_id=$1 AND status='done'`, dbid); n != 0 {
			t.Error("a done backup appeared on the skip path")
		}
	})
}

func TestFinalBackupNoTargetDeletesPlainly(t *testing.T) {
	e := newDelEnv(t, fakeDockerReal(t))
	dbid := e.database(t, "main", "postgres", "18", "pw-1234567", "")
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM project_backup_targets WHERE project_id=$1`, e.proj); err != nil {
		t.Fatal(err)
	}
	pg, vol := e.resources(t, dbid)
	dockerCLI(t, "", "run", "-d", "--name", pg, "alpine:3", "sleep", "300")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", pg).Run() })
	e.markDeleting(t, dbid)
	if err := e.dbm.HandleDelete(context.Background(), e.deleteJob(dbid, false, e.owner)); err != nil {
		t.Fatal(err)
	}
	if containerExists(pg) || volumeExists(vol) {
		t.Error("container or volume left")
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM backups WHERE database_id=$1`, dbid); n != 0 {
		t.Error("a backup row appeared")
	}
	if meta := e.auditMeta(t, "database.deleted"); !strings.Contains(meta, `"final_backup": "none"`) {
		t.Fatalf("audit: %q", meta)
	}
}

// fakeDockerReal is the real Docker client (the delete removes real containers).
func fakeDockerReal(t *testing.T) dockerx.Docker { return realDocker(t, "alpine:3") }

// A retry after the backup succeeded (a later step failed) reuses the final
// backup instead of dumping the database again.
func TestFinalBackupRetryReusesTheDoneBackup(t *testing.T) {
	e := newRunEnv(t, fakeDocker([]byte("-- dump\n"), 0))
	dbid := e.database(t, "main", "postgres", "18", "pw-1234567", "")
	e.setStatus(t, dbid, "deleting")
	d, err := e.svc.DB.GetDatabase(context.Background(), dbid)
	if err != nil {
		t.Fatal(err)
	}
	owner := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, owner, "owner")
	job := db.Job{ID: 1, Type: "database_delete", ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: owner, Valid: true}}

	id1, code, err := e.svc.TakeFinal(context.Background(), job, d)
	if err != nil || code != "" {
		t.Fatalf("first: %v %q", err, code)
	}
	id2, code, err := e.svc.TakeFinal(context.Background(), job, d)
	if err != nil || code != "" || id2 != id1 {
		t.Fatalf("second: %v %q %v %v", err, code, id1, id2)
	}
	if n := claimedDumps(e); n != 1 {
		t.Errorf("the database was dumped %d times", n)
	}
	// Somebody else's open backup makes the delete wait, not run beside it.
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM backups WHERE id=$1`, id1); err != nil {
		t.Fatal(err)
	}
	e.backup(t, dbid, "main", "postgres", "18", contracts.BackupManual, &e.admin)
	if _, _, err := e.svc.TakeFinal(context.Background(), job, d); err == nil {
		t.Fatal("a final backup ran beside an open manual one")
	}
}

// A busy backup gate (another backup still running past the wait) is not a
// failed backup: the delete is retried later, not blocked.
func TestFinalBackupBusyGateRetriesTheDelete(t *testing.T) {
	e := newRunEnv(t, fakeDocker([]byte("-- dump\n"), 0))
	dbid := e.database(t, "main", "postgres", "18", "pw-1234567", "")
	e.setStatus(t, dbid, "deleting")
	d, err := e.svc.DB.GetDatabase(context.Background(), dbid)
	if err != nil {
		t.Fatal(err)
	}
	owner := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, e.proj, owner, "owner")
	job := db.Job{ID: 1, Type: "database_delete", ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: owner, Valid: true}}

	release, err := RunGate.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.svc.BusyWait = 150 * time.Millisecond
	_, code, err := e.svc.TakeFinal(context.Background(), job, d)
	e.svc.BusyWait = 0
	if err == nil || code != "" || queue.IsPermanent(err) {
		t.Fatalf("a busy gate must be a retryable error, got code %q err %v", code, err)
	}
	release()

	// Once the gate is free the retry takes the backup.
	if _, code, err := e.svc.TakeFinal(context.Background(), job, d); err != nil || code != "" {
		t.Fatalf("retry: %v %q", err, code)
	}
}

func claimedDumps(e *runEnv) int { return claimed(e.svc.Docker.(*dockerx.Fake)) }

// Finals are never pruned, and a deleted database's finals stay listed under its slug.
func TestFinalBackupsOfADeletedDatabaseSurvivePrune(t *testing.T) {
	e := newRunEnv(t, fakeDocker(nil, 0))
	ctx := context.Background()
	gone := uuid.New() // a database that no longer has a row
	st := e.srv.store(t, testBucket)
	base := time.Now().UTC().Add(-100 * 24 * time.Hour)
	var finals []uuid.UUID
	ins := func(kind string, i int) uuid.UUID {
		key := fmt.Sprintf("modulo/pa/gone-db/%s/%03d.sql.gz.age", kind, i)
		if _, err := st.Put(ctx, key, strings.NewReader("x"), nil); err != nil {
			t.Fatal(err)
		}
		var id uuid.UUID
		at := base.Add(time.Duration(i) * time.Hour)
		if err := e.pool.QueryRow(ctx, `INSERT INTO backups (project_id, database_id, database_slug, database_kind, kind, status, object_key, size_bytes, sha256,
			recipient_fingerprint, created_at, finished_at) VALUES ($1,$2,'gone-db','postgres',$3,'done',$4,1,decode(repeat('ab',32),'hex'),'aaaaaaaaaaaa',$5,$5) RETURNING id`,
			e.proj, gone, kind, key, at).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	for i := 0; i < 4; i++ {
		finals = append(finals, ins("final", i))
	}
	for i := 0; i < 12; i++ {
		ins("daily", i)
	}
	job := db.Job{ID: 1, Type: "backup_prune", Payload: []byte(fmt.Sprintf(`{"database_id":%q}`, gone)), ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}}
	if err := e.svc.Prune(ctx, job); err != nil {
		t.Fatal(err)
	}
	keys := map[string]bool{}
	for _, k := range e.bucketKeys(t) {
		keys[k] = true
	}
	for _, id := range finals {
		r := e.row(t, id)
		if r.Status != "done" || !keys[r.Key] {
			t.Errorf("a final backup was pruned: %+v", r)
		}
	}
	if n := testdb.Count(t, e.pool, `SELECT 1 FROM backups WHERE database_id=$1 AND kind='daily' AND status='done'`, gone); n != 7 {
		t.Errorf("%d dailies left, want 7", n)
	}
}
