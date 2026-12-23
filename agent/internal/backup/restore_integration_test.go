//go:build integration

package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// backup_restore against a real database, real S3, real Docker (a real
// Postgres for the source and for each scratch database, and the real psql
// helper from the database's own image).

// restoreHandlers is the worker's table. There is no database_create handler: the
// test plays the part of dbmgr (provisionScratch), and only checks that the
// restore queued the job the normal way.
func (r *runEnv) restoreWorkers(t *testing.T) {
	t.Helper()
	r.svc.ReadyPoll = 40 * time.Millisecond
	r.svc.applyFault = func(attempt int) string {
		if f := r.fault.Load(); f != nil {
			return (*f)(attempt)
		}
		return ""
	}
	r.run(t, queue.Handlers{"backup_run": r.svc.Run, "backup_prune": r.svc.Prune, "backup_restore": r.svc.Restore,
		"database_create": func(context.Context, db.Job) error { return nil }})
}

// restore plays the panel: a restore_requests row with the private key sealed to
// the agent, and its job.
func (r *runEnv) restore(t *testing.T, backup uuid.UUID, requester uuid.UUID, target, privateKey string) (uuid.UUID, int64) {
	t.Helper()
	in, _ := json.Marshal(contracts.BackupRestoreInput{PrivateKey: privateKey})
	sealed, err := secrets.Seal(r.kp.Public(), in)
	if err != nil {
		t.Fatal(err)
	}
	var id uuid.UUID
	if err := r.pool.QueryRow(context.Background(), `INSERT INTO restore_requests (project_id, backup_id, target, user_id, sealed_input, key_id)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`, r.proj, backup, target, requester, sealed, r.kp.KeyID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	jid := testdb.Job(t, r.pool, "backup_restore", fmt.Sprintf(`{"restore_id":%q}`, id), &r.proj, &requester)
	return id, jid
}

type restoreRow struct {
	Status, Code string
	Target       uuid.UUID
	KeyLeft      bool
}

func (r *runEnv) restoreRow(t *testing.T, id uuid.UUID) restoreRow {
	t.Helper()
	var x restoreRow
	var target *uuid.UUID
	if err := r.pool.QueryRow(context.Background(), `SELECT status, coalesce(error_code,''), target_database_id, sealed_input IS NOT NULL
		FROM restore_requests WHERE id=$1`, id).Scan(&x.Status, &x.Code, &target, &x.KeyLeft); err != nil {
		t.Fatal(err)
	}
	if target != nil {
		x.Target = *target
	}
	return x
}

// waitRestore waits for the request to finish.
func (r *runEnv) waitRestore(t *testing.T, id uuid.UUID) restoreRow {
	t.Helper()
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		if x := r.restoreRow(t, id); x.Status == "done" || x.Status == "failed" {
			return x
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("restore %s never finished: %+v", id, r.restoreRow(t, id))
	return restoreRow{}
}

func (r *runEnv) scratchCount(t *testing.T) int {
	t.Helper()
	return testdb.Count(t, r.pool, `SELECT 1 FROM databases WHERE slug LIKE '%-restore-%'`)
}

// provisionScratch plays dbmgr for the scratch database the restore asked for:
// wait for the row, start a real Postgres under its name on the project network,
// seal its password and mark it ready.
func (r *runEnv) provisionScratch(t *testing.T, img dbmgr.Image, network string, rid uuid.UUID) (slug, pw, container string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var dbid uuid.UUID
	for {
		if x := r.restoreRow(t, rid); x.Target != uuid.Nil {
			dbid = x.Target
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the restore never created its scratch database")
		}
		time.Sleep(30 * time.Millisecond)
	}
	if err := r.pool.QueryRow(context.Background(), `SELECT slug FROM databases WHERE id=$1`, dbid).Scan(&slug); err != nil {
		t.Fatal(err)
	}
	pw = "scratch-pw-" + hex.EncodeToString(randBytes(6))
	container = realPg(t, img.Ref, network, slug, pw)
	sealed, err := secrets.Seal(r.kp.Public(), []byte(pw))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(context.Background(), `UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$2, sealed_rw_password=$2, key_id=$3, image_ref=$4 WHERE id=$1`,
		dbid, sealed, r.kp.KeyID, img.Ref); err != nil {
		t.Fatal(err)
	}
	return slug, pw, container
}

func encryptGz(t *testing.T, rec age.Recipient, plain string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := EncryptTo(&buf, rec)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(w)
	if _, err := gz.Write([]byte(plain)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// plant stores obj in the bucket and inserts a finished Postgres backup row for
// it (sha is the row's recorded sha256 of the object; nil means the real one).
func (r *runEnv) plant(t *testing.T, dbKind string, obj, sha []byte) uuid.UUID {
	t.Helper()
	id := uuid.New()
	key := "modulo/planted/" + id.String() + ".sql.gz.age"
	if _, err := r.srv.store(t, testBucket).Put(context.Background(), key, bytes.NewReader(obj), nil); err != nil {
		t.Fatal(err)
	}
	if sha == nil {
		s := sha256.Sum256(obj)
		sha = s[:]
	}
	var bid uuid.UUID
	if err := r.pool.QueryRow(context.Background(), `INSERT INTO backups (project_id, database_id, database_slug, database_kind, engine_version, kind, status,
		object_key, size_bytes, sha256, recipient_fingerprint, started_at, finished_at)
		VALUES ($1, $2, 'planted', $3, '18', 'manual', 'done', $4, $5, $6, 'aaaaaaaaaaaa', now(), now()) RETURNING id`,
		r.proj, uuid.New(), dbKind, key, len(obj), sha).Scan(&bid); err != nil {
		t.Fatal(err)
	}
	return bid
}

func (r *runEnv) noKeyLeft(t *testing.T) {
	t.Helper()
	if n := testdb.Count(t, r.pool, `SELECT 1 FROM restore_requests WHERE sealed_input IS NOT NULL AND status NOT IN ('queued')`); n != 0 {
		t.Errorf("%d finished or running requests still hold a sealed key", n)
	}
}

func TestRestoreRealPostgres(t *testing.T) {
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	dk := realDocker(t, img.Ref)
	e := newRunEnv(t, dk)
	network := projectNetwork(t, e.proj)
	// Something of the project stays on the network (as an app would), so removing a
	// scratch database never tries to free the network.
	startContainer(t, "test-keep-", "--network", network, "--label", contracts.LabelProject+"="+e.proj.String(),
		"--entrypoint", "sleep", img.Ref, "3600")
	appPw := "app-password-" + hex.EncodeToString(randBytes(6))
	canary := "CANARY-" + hex.EncodeToString(randBytes(24))
	pg := realPg(t, img.Ref, network, "main-pg", appPw)
	psqlStdin(t, pg, "app", "app", appPw, []byte(strings.ReplaceAll(seedSQL, "@CANARY@", canary)))
	dbid := e.database(t, "main-pg", "postgres", "18", appPw, "")
	e.restoreWorkers(t)

	q := e.backup(t, dbid, "main-pg", "postgres", "18", contracts.BackupManual, &e.admin)
	waitJob(t, e.pool, q.job.ID, "succeeded")
	if b := e.row(t, q.b.ID); b.Status != "done" {
		t.Fatalf("backup: %+v", b)
	}
	wrong := newKey(t).String()

	t.Run("round trip: backup, restore to a scratch database, same rows", func(t *testing.T) {
		rid, jid := e.restore(t, q.b.ID, e.admin, "scratch", e.age)
		slug, pw, scratch := e.provisionScratch(t, img, network, rid)
		got := e.waitRestore(t, rid)
		waitJob(t, e.pool, jid, "succeeded")
		if got.Status != "done" || got.Code != "" || got.KeyLeft {
			t.Fatalf("restore: %+v", got)
		}
		if !strings.HasPrefix(slug, "main-pg-restore-") || len(slug) > 30 {
			t.Errorf("scratch name %q", slug)
		}
		want := psql(t, pg, "app", "app", checksumsSQL, appPw)
		have := psql(t, scratch, "app", "app", checksumsSQL, pw)
		if want == "" || have != want {
			t.Fatalf("restored rows differ\nwant:\n%s\ngot:\n%s", want, have)
		}
		// The scratch database was made the normal way: a database_create job as the requester.
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type='database_create' AND requested_by=$1 AND payload->>'database_id'=$2`, e.admin, got.Target.String()); n != 1 {
			t.Errorf("%d database_create jobs for the scratch database", n)
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM audit_log WHERE action='backup.restored' AND actor_id=$1`, e.admin); n != 1 {
			t.Errorf("%d backup.restored audit rows", n)
		}
		if left := dockerCLI(t, "", "ps", "-a", "-q", "--filter", "label="+contracts.LabelDump+"=1"); left != "" {
			t.Errorf("helpers left: %s", left)
		}
	})

	t.Run("a wrong key fails with key_mismatch and nothing is created", func(t *testing.T) {
		before := e.scratchCount(t)
		rid, _ := e.restore(t, q.b.ID, e.admin, "scratch", wrong)
		got := e.waitRestore(t, rid)
		if got.Status != "failed" || got.Code != contracts.BackupErrKeyMismatch || got.KeyLeft || got.Target != uuid.Nil {
			t.Fatalf("restore: %+v", got)
		}
		if e.scratchCount(t) != before {
			t.Error("a wrong key still created a database")
		}
	})

	t.Run("a garbage key is key_invalid", func(t *testing.T) {
		before := e.scratchCount(t)
		for _, k := range []string{"not a key at all", "", "age1" + strings.Repeat("q", 58), "AGE-SECRET-KEY-1QQQQ"} {
			rid, _ := e.restore(t, q.b.ID, e.admin, "scratch", k)
			got := e.waitRestore(t, rid)
			if got.Status != "failed" || got.Code != contracts.BackupErrKeyInvalid || got.KeyLeft {
				t.Fatalf("key %q: %+v", k, got)
			}
		}
		if e.scratchCount(t) != before {
			t.Error("a garbage key created a database")
		}
	})

	t.Run("a damaged object is corrupt and nothing is applied", func(t *testing.T) {
		good := e.object(t, e.row(t, q.b.ID).Key)
		flipped := append([]byte(nil), good...)
		flipped[len(flipped)/2] ^= 0x01
		swapSrc := encryptGz(t, mustIdentity(t, e.age).Recipient(), "CREATE TABLE swapped (a int);\n")
		goodSum := sha256.Sum256(good)
		cases := map[string]uuid.UUID{
			"flipped byte":    e.plant(t, "postgres", flipped, goodSum[:]),
			"truncated":       e.plant(t, "postgres", good[:len(good)-100], goodSum[:]),
			"appended junk":   e.plant(t, "postgres", append(append([]byte(nil), good...), []byte("junk junk junk")...), goodSum[:]),
			"swapped object":  e.plant(t, "postgres", swapSrc, goodSum[:]),
			"flipped, no sum": e.plant(t, "postgres", flipped, nil),
		}
		before := e.scratchCount(t)
		for name, bid := range cases {
			rid, _ := e.restore(t, bid, e.admin, "scratch", e.age)
			got := e.waitRestore(t, rid)
			if got.Status != "failed" || got.Code != contracts.BackupErrCorrupt || got.KeyLeft || got.Target != uuid.Nil {
				t.Errorf("%s: %+v", name, got)
			}
		}
		if e.scratchCount(t) != before {
			t.Error("a corrupt object still created a database")
		}
	})

	t.Run("a bad statement: three attempts, each scratch database removed, nothing left", func(t *testing.T) {
		bad := encryptGz(t, mustIdentity(t, e.age).Recipient(),
			"CREATE TABLE half (a int);\nINSERT INTO half VALUES (1), (2);\nTHIS IS NOT SQL;\nCREATE TABLE never (a int);\n")
		bid := e.plant(t, "postgres", bad, nil)
		prov := e.autoProvision(t, img, network)
		rid, _ := e.restore(t, bid, e.admin, "scratch", e.age)
		got := e.waitRestore(t, rid)
		if got.Status != "failed" || got.Code != contracts.BackupErrRestoreFailed || got.KeyLeft {
			t.Fatalf("restore: %+v", got)
		}
		prov.stop()
		e.expectCleanFailure(t, rid, prov, 3, contracts.BackupErrRestoreFailed)
	})

	t.Run("a good dump from another database restores too", func(t *testing.T) {
		ok := encryptGz(t, mustIdentity(t, e.age).Recipient(), "CREATE TABLE fine (a int);\nINSERT INTO fine VALUES (1), (2), (3);\n")
		rid, _ := e.restore(t, e.plant(t, "postgres", ok, nil), e.admin, "scratch", e.age)
		_, pw, scratch := e.provisionScratch(t, img, network, rid)
		if got := e.waitRestore(t, rid); got.Status != "done" {
			t.Fatalf("restore: %+v", got)
		}
		if n := psql(t, scratch, "app", "app", `SELECT count(*) FROM fine`, pw); n != "3" {
			t.Errorf("rows: %s", n)
		}
	})

	t.Run("same, Redis and a missing object are refused with fixed codes", func(t *testing.T) {
		before := e.scratchCount(t)
		ok := encryptGz(t, mustIdentity(t, e.age).Recipient(), "SELECT 1;\n")
		cases := []struct {
			name, code string
			bid        uuid.UUID
			target     string
		}{
			{"same", contracts.BackupErrUnsupported, e.plant(t, "postgres", ok, nil), "same"},
			{"redis", contracts.BackupErrUnsupported, e.plant(t, "redis", ok, nil), "scratch"},
		}
		gone := e.plant(t, "postgres", ok, nil)
		if _, err := e.pool.Exec(context.Background(), `UPDATE backups SET object_key = object_key || '-gone' WHERE id=$1`, gone); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, struct {
			name, code string
			bid        uuid.UUID
			target     string
		}{"object gone", contracts.BackupErrObjectMissing, gone, "scratch"})
		for _, c := range cases {
			rid, _ := e.restore(t, c.bid, e.admin, c.target, e.age)
			got := e.waitRestore(t, rid)
			if got.Status != "failed" || got.Code != c.code || got.KeyLeft {
				t.Errorf("%s: %+v", c.name, got)
			}
		}
		if e.scratchCount(t) != before {
			t.Error("a refused restore created a database")
		}
	})

	t.Run("a developer's restore job is refused and the sweep removes the key", func(t *testing.T) {
		rid, jid := e.restore(t, q.b.ID, e.dev, "scratch", e.age)
		r := waitJobDone(t, e.pool, jid)
		if r.Status != "failed" {
			t.Fatalf("job: %+v", r)
		}
		if got := e.restoreRow(t, rid); got.Status != "queued" || !got.KeyLeft {
			t.Fatalf("the queue refused the job before it opened the key: %+v", got)
		}
		if _, err := e.pool.Exec(context.Background(), `UPDATE restore_requests SET created_at = now() - interval '11 minutes' WHERE id=$1`, rid); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RestoreSweepSource().Enqueue(context.Background(), time.Now()); err != nil {
			t.Fatal(err)
		}
		if got := e.restoreRow(t, rid); got.KeyLeft {
			t.Error("the sweep left the sealed key")
		}
	})

	t.Run("a role revoked before the job runs is refused by the agent too", func(t *testing.T) {
		// The queue checks the role; this is the agent's own check.
		in, _ := json.Marshal(contracts.BackupRestoreInput{PrivateKey: e.age})
		sealed, _ := secrets.Seal(e.kp.Public(), in)
		var rid uuid.UUID
		if err := e.pool.QueryRow(context.Background(), `INSERT INTO restore_requests (project_id, backup_id, target, user_id, sealed_input, key_id)
			VALUES ($1,$2,'scratch',$3,$4,$5) RETURNING id`, e.proj, q.b.ID, e.dev, sealed, e.kp.KeyID).Scan(&rid); err != nil {
			t.Fatal(err)
		}
		job := db.Job{ID: 1, Type: "backup_restore", Payload: []byte(fmt.Sprintf(`{"restore_id":%q}`, rid)),
			ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.dev, Valid: true}}
		if err := e.svc.Restore(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		if got := e.restoreRow(t, rid); got.Status != "failed" || got.Code != contracts.DbErrForbidden || got.KeyLeft {
			t.Fatalf("restore: %+v", got)
		}
	})

	t.Run("a cancelled restore leaves no key and ends interrupted", func(t *testing.T) {
		// A project may hold 4 databases: free the scratch ones the earlier cases made.
		if _, err := e.pool.Exec(context.Background(), `DELETE FROM databases WHERE slug LIKE '%-restore-%'`); err != nil {
			t.Fatal(err)
		}
		in, _ := json.Marshal(contracts.BackupRestoreInput{PrivateKey: e.age})
		sealed, _ := secrets.Seal(e.kp.Public(), in)
		var rid uuid.UUID
		if err := e.pool.QueryRow(context.Background(), `INSERT INTO restore_requests (project_id, backup_id, target, user_id, sealed_input, key_id)
			VALUES ($1,$2,'scratch',$3,$4,$5) RETURNING id`, e.proj, q.b.ID, e.admin, sealed, e.kp.KeyID).Scan(&rid); err != nil {
			t.Fatal(err)
		}
		job := db.Job{ID: 1, Type: "backup_restore", Payload: []byte(fmt.Sprintf(`{"restore_id":%q}`, rid)),
			ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.admin, Valid: true}}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { // cancel while it waits for a scratch database nobody provisions
			for ctx.Err() == nil {
				var target *uuid.UUID
				_ = e.pool.QueryRow(context.Background(), `SELECT target_database_id FROM restore_requests WHERE id=$1`, rid).Scan(&target)
				if target != nil {
					cancel()
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		if err := e.svc.Restore(ctx, job); err != nil {
			t.Fatal(err)
		}
		if got := e.restoreRow(t, rid); got.Status != "failed" || got.Code != contracts.BackupErrInterrupted || got.KeyLeft {
			t.Fatalf("restore: %+v", got)
		}
	})

	t.Run("a crashed attempt is failed, never rerun", func(t *testing.T) {
		rid, jid := e.restore(t, q.b.ID, e.admin, "scratch", e.age)
		// The agent died after claiming: running, key gone.
		if _, err := e.pool.Exec(context.Background(), `UPDATE restore_requests SET status='running', started_at=now(), sealed_input=NULL WHERE id=$1`, rid); err != nil {
			t.Fatal(err)
		}
		waitJob(t, e.pool, jid, "succeeded")
		if got := e.restoreRow(t, rid); got.Status != "failed" || got.Code != contracts.BackupErrInterrupted {
			t.Fatalf("restore: %+v", got)
		}
	})

	t.Run("an apply failure on attempt 1 is retried with a fresh database and succeeds", func(t *testing.T) {
		e.clearScratch(t)
		sibling := e.sibling(t, img, network, "main-pg-restore-deadbeef")
		prov := e.autoProvision(t, img, network)
		fail := func(attempt int) string {
			if attempt == 1 {
				return contracts.BackupErrRestoreFailed
			}
			return ""
		}
		e.fault.Store(&fail)
		defer e.fault.Store(nil)
		rid, jid := e.restore(t, q.b.ID, e.admin, "scratch", e.age)
		got := e.waitRestore(t, rid)
		waitJob(t, e.pool, jid, "succeeded")
		prov.stop()
		if got.Status != "done" || got.Code != "" || got.KeyLeft {
			t.Fatalf("restore: %+v", got)
		}
		made := prov.all()
		if len(made) != 2 {
			t.Fatalf("%d scratch databases were made, want 2", len(made))
		}
		if e.containerExists(made[0].container) || e.volumeExists(made[0].volume) || e.rowExists(t, made[0].id) {
			t.Error("the first attempt's scratch database is still there")
		}
		if !e.containerExists(made[1].container) || got.Target != made[1].id {
			t.Errorf("the second attempt's database is missing or not the recorded target: %+v", got)
		}
		want := psql(t, pg, "app", "app", checksumsSQL, appPw)
		if have := psql(t, made[1].container, "app", "app", checksumsSQL, made[1].pw); want == "" || have != want {
			t.Errorf("restored rows differ\nwant:\n%s\ngot:\n%s", want, have)
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM restore_requests WHERE id=$1 AND attempt=2 AND NOT scratch_removed`, rid); n != 1 {
			t.Error("the request does not say attempt 2")
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type='database_create' AND payload->>'database_id' = ANY($1)`, []string{made[0].id.String(), made[1].id.String()}); n != 2 {
			t.Errorf("%d database_create jobs, want 2", n)
		}
		e.removedAudits(t, rid, 1)
		// Nothing but the first attempt's own database was touched.
		e.siblingSurvives(t, sibling, dbid, pg)
	})

	t.Run("three failures end failed, the scratch database is gone and the audit says so", func(t *testing.T) {
		e.clearScratch(t)
		sibling := e.sibling(t, img, network, "main-pg-restore-deadbeef")
		prov := e.autoProvision(t, img, network)
		fail := func(int) string { return contracts.BackupErrScratchFailed }
		e.fault.Store(&fail)
		defer e.fault.Store(nil)
		rid, _ := e.restore(t, q.b.ID, e.admin, "scratch", e.age)
		got := e.waitRestore(t, rid)
		prov.stop()
		if got.Status != "failed" || got.Code != contracts.BackupErrScratchFailed || got.KeyLeft {
			t.Fatalf("restore: %+v", got)
		}
		e.expectCleanFailure(t, rid, prov, 3, contracts.BackupErrScratchFailed)
		e.siblingSurvives(t, sibling, dbid, pg)
	})

	t.Run("failures that cannot change are not retried", func(t *testing.T) {
		// After the scratch database exists: removed, one attempt only.
		for _, code := range []string{contracts.BackupErrTimeout, contracts.BackupErrCorrupt, contracts.BackupErrObjectMissing} {
			e.clearScratch(t)
			prov := e.autoProvision(t, img, network)
			fail := func(int) string { return code }
			e.fault.Store(&fail)
			rid, _ := e.restore(t, q.b.ID, e.admin, "scratch", e.age)
			got := e.waitRestore(t, rid)
			prov.stop()
			e.fault.Store(nil)
			if got.Status != "failed" || got.Code != code {
				t.Fatalf("%s: %+v", code, got)
			}
			e.expectCleanFailure(t, rid, prov, 1, code)
		}
		// Before it exists: a full project (limit_reached), a wrong key, a damaged object.
		e.clearScratch(t)
		for n := testdb.Count(t, e.pool, `SELECT 1 FROM databases WHERE project_id=$1`, e.proj); n < 4; n++ {
			e.database(t, fmt.Sprintf("fill-%d", n), "postgres", "18", appPw, "")
		}
		jobs := testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type='database_create'`)
		rid, _ := e.restore(t, q.b.ID, e.admin, "scratch", e.age)
		got := e.waitRestore(t, rid)
		if got.Status != "failed" || got.Code != contracts.BackupErrLimitReached || got.Target != uuid.Nil {
			t.Fatalf("limit: %+v", got)
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM restore_requests WHERE id=$1 AND attempt=1 AND NOT scratch_removed`, rid); n != 1 {
			t.Error("limit_reached made more than one attempt")
		}
		if testdb.Count(t, e.pool, `SELECT 1 FROM jobs WHERE type='database_create'`) != jobs {
			t.Error("limit_reached queued a database_create job")
		}
		e.removedAudits(t, rid, 0)
		if _, err := e.pool.Exec(context.Background(), `DELETE FROM databases WHERE slug LIKE 'fill-%'`); err != nil {
			t.Fatal(err)
		}
		rid, _ = e.restore(t, q.b.ID, e.admin, "scratch", wrong)
		if got := e.waitRestore(t, rid); got.Code != contracts.BackupErrKeyMismatch || got.Target != uuid.Nil {
			t.Fatalf("wrong key: %+v", got)
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM restore_requests WHERE id=$1 AND attempt=0`, rid); n != 1 {
			t.Error("a wrong key got as far as an attempt")
		}
		e.removedAudits(t, rid, 0)
	})

	t.Run("a crashed restore's scratch database is removed and nothing else", func(t *testing.T) {
		e.clearScratch(t)
		// A running request, key gone, with its own scratch database (container, volume, row).
		in, _ := json.Marshal(contracts.BackupRestoreInput{PrivateKey: e.age})
		sealed, _ := secrets.Seal(e.kp.Public(), in)
		var rid uuid.UUID
		if err := e.pool.QueryRow(context.Background(), `INSERT INTO restore_requests (project_id, backup_id, target, user_id, sealed_input, key_id)
			VALUES ($1,$2,'scratch',$3,$4,$5) RETURNING id`, e.proj, q.b.ID, e.admin, sealed, e.kp.KeyID).Scan(&rid); err != nil {
			t.Fatal(err)
		}
		own := e.sibling(t, img, network, ScratchSlug("main-pg", rid))
		other := e.sibling(t, img, network, "main-pg-restore-deadbeef")
		if _, err := e.pool.Exec(context.Background(), `UPDATE restore_requests SET status='running', started_at=now(), sealed_input=NULL, attempt=2, target_database_id=$2 WHERE id=$1`, rid, own.id); err != nil {
			t.Fatal(err)
		}
		job := db.Job{ID: 1, Type: "backup_restore", Payload: []byte(fmt.Sprintf(`{"restore_id":%q}`, rid)),
			ProjectID: uuid.NullUUID{UUID: e.proj, Valid: true}, RequestedBy: uuid.NullUUID{UUID: e.admin, Valid: true}}
		if err := e.svc.Restore(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		got := e.restoreRow(t, rid)
		if got.Status != "failed" || got.Code != contracts.BackupErrInterrupted || got.KeyLeft || got.Target != uuid.Nil {
			t.Fatalf("restore: %+v", got)
		}
		if e.containerExists(own.container) || e.volumeExists(own.volume) || e.rowExists(t, own.id) {
			t.Error("the crashed restore's scratch database was not removed")
		}
		if n := testdb.Count(t, e.pool, `SELECT 1 FROM restore_requests WHERE id=$1 AND scratch_removed`, rid); n != 1 {
			t.Error("the request does not say the scratch database was removed")
		}
		e.removedAudits(t, rid, 1)
		e.siblingSurvives(t, other, dbid, pg)

		// A request whose recorded target is some other database (here the source
		// itself) never causes a delete: the slug is not this request's scratch name.
		var rid2 uuid.UUID
		if err := e.pool.QueryRow(context.Background(), `INSERT INTO restore_requests (project_id, backup_id, target, user_id, sealed_input, key_id, status, started_at, target_database_id)
			VALUES ($1,$2,'scratch',$3,NULL,$5,'running',now(),$4) RETURNING id`, e.proj, q.b.ID, e.admin, dbid, e.kp.KeyID).Scan(&rid2); err != nil {
			t.Fatal(err)
		}
		job.Payload = []byte(fmt.Sprintf(`{"restore_id":%q}`, rid2))
		if err := e.svc.Restore(context.Background(), job); err != nil {
			t.Fatal(err)
		}
		if got := e.restoreRow(t, rid2); got.Status != "failed" || got.Code != contracts.BackupErrInterrupted {
			t.Fatalf("restore: %+v", got)
		}
		e.removedAudits(t, rid2, 0)
		if !e.rowExists(t, dbid) || !e.containerExists(pg) {
			t.Fatal("a restore's cleanup touched a database that was not its scratch database")
		}
		e.siblingSurvives(t, other, dbid, pg)
	})

	t.Run("no key in logs, audit, job payloads or request rows", func(t *testing.T) {
		e.noKeyLeft(t)
		var audit, jobs, reqs string
		must := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		must(e.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(metadata::text, ' '), '') FROM audit_log`).Scan(&audit))
		must(e.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(payload::text || coalesce(error,''), ' '), '') FROM jobs`).Scan(&jobs))
		must(e.pool.QueryRow(context.Background(), `SELECT coalesce(string_agg(r::text, ' '), '') FROM restore_requests r`).Scan(&reqs))
		for name, key := range map[string]string{"project key": e.age, "wrong key": wrong} {
			secret := strings.TrimPrefix(key, "AGE-SECRET-KEY-")
			for where, text := range map[string]string{"logs": e.logs.String(), "audit": audit, "jobs": jobs, "restore_requests": reqs} {
				if strings.Contains(text, secret) {
					t.Errorf("the %s is in the %s", name, where)
				}
			}
		}
		for _, leak := range []string{appPw, canary, e.srv.SecretKey} {
			if strings.Contains(e.logs.String(), leak) || strings.Contains(audit, leak) {
				t.Errorf("a log line or audit row holds %q", leak[:8])
			}
		}
	})
}

func mustIdentity(t *testing.T, s string) *age.X25519Identity {
	t.Helper()
	id, err := ParseIdentity(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// waitJobDone waits for a job to end, succeeded or failed.
func waitJobDone(t *testing.T, pool *pgxpool.Pool, id int64) testdb.JobRow {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if r := testdb.GetJob(t, pool, id); r.Status == "succeeded" || r.Status == "failed" {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("job %d never ended: %+v", id, testdb.GetJob(t, pool, id))
	return testdb.JobRow{}
}

// ---- the retry and cleanup helpers

type provisioned struct {
	id                uuid.UUID
	slug, pw          string
	container, volume string
}

// scratchProv plays dbmgr for every scratch database a restore asks for: it watches for
// new 'creating' rows named like a scratch database, starts a real Postgres under the
// row's generated container name (and a labelled volume, as dbmgr does), seals its
// password and marks the row ready.
type scratchProv struct {
	mu       sync.Mutex
	made     []provisioned
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

func (p *scratchProv) all() []provisioned {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]provisioned(nil), p.made...)
}

func (p *scratchProv) stop() { p.stopOnce.Do(func() { close(p.stopCh) }); <-p.doneCh }

func (r *runEnv) autoProvision(t *testing.T, img dbmgr.Image, network string) *scratchProv {
	t.Helper()
	p := &scratchProv{stopCh: make(chan struct{}), doneCh: make(chan struct{})}
	t.Cleanup(p.stop)
	go func() {
		defer close(p.doneCh)
		seen := map[uuid.UUID]bool{}
		for {
			select {
			case <-p.stopCh:
				return
			case <-time.After(30 * time.Millisecond):
			}
			rows, err := r.pool.Query(context.Background(), `SELECT id FROM databases WHERE project_id=$1 AND status='creating' AND slug LIKE '%-restore-%'`, r.proj)
			if err != nil {
				continue
			}
			var ids []uuid.UUID
			for rows.Next() {
				var id uuid.UUID
				if rows.Scan(&id) == nil && !seen[id] {
					ids = append(ids, id)
				}
			}
			rows.Close()
			for _, id := range ids {
				seen[id] = true
				m, err := r.provisionRow(img, network, id)
				if err != nil {
					t.Errorf("provision %s: %v", id, err)
					continue
				}
				p.mu.Lock()
				p.made = append(p.made, m)
				p.mu.Unlock()
			}
		}
	}()
	return p
}

// provisionRow starts the real container and volume of a database row and marks it ready.
func (r *runEnv) provisionRow(img dbmgr.Image, network string, id uuid.UUID) (provisioned, error) {
	var m provisioned
	m.id = id
	if err := r.pool.QueryRow(context.Background(), `SELECT slug, container_name, volume_name FROM databases WHERE id=$1`, id).Scan(&m.slug, &m.container, &m.volume); err != nil {
		return m, err
	}
	m.pw = "scratch-pw-" + hex.EncodeToString(randBytes(6))
	run := func(args ...string) error {
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			return fmt.Errorf("docker %s: %v: %.300s", args[0], err, out)
		}
		return nil
	}
	if err := run("volume", "create", "--label", contracts.LabelDatabase+"="+id.String(), m.volume); err != nil {
		return m, err
	}
	if err := run("run", "-d", "--name", m.container, "--network", network, "--network-alias", m.slug,
		"--label", contracts.LabelProject+"="+r.proj.String(), "-v", m.volume+":/var/lib/postgresql",
		"-e", "POSTGRES_USER=modulo_admin", "-e", "POSTGRES_PASSWORD=adminpw", "-e", "POSTGRES_DB=postgres", img.Ref); err != nil {
		return m, err
	}
	deadline := time.Now().Add(90 * time.Second)
	for {
		out, err := exec.Command("docker", "exec", m.container, "psql", "-h", "127.0.0.1", "-U", "modulo_admin", "-d", "postgres", "-Atc", "select 1").CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			break
		}
		if time.Now().After(deadline) {
			return m, fmt.Errorf("postgres did not start: %s", out)
		}
		time.Sleep(300 * time.Millisecond)
	}
	for _, sql := range []string{fmt.Sprintf(`CREATE ROLE app LOGIN PASSWORD '%s'`, m.pw), `CREATE DATABASE app OWNER app`} {
		if out, err := exec.Command("docker", "exec", "-e", "PGPASSWORD=adminpw", m.container, "psql", "-h", "127.0.0.1", "-U", "modulo_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-c", sql).CombinedOutput(); err != nil {
			return m, fmt.Errorf("psql: %v: %.300s", err, out)
		}
	}
	sealed, err := secrets.Seal(r.kp.Public(), []byte(m.pw))
	if err != nil {
		return m, err
	}
	_, err = r.pool.Exec(context.Background(), `UPDATE databases SET status='ready', sealed_password=$2, sealed_ro_password=$2, sealed_rw_password=$2, key_id=$3, image_ref=$4 WHERE id=$1`,
		id, sealed, r.kp.KeyID, img.Ref)
	return m, err
}

// sibling is a database of the same project with its own container and volume
// that a cleanup must never touch.
func (r *runEnv) sibling(t *testing.T, img dbmgr.Image, network, slug string) provisioned {
	t.Helper()
	row, err := r.svc.DB.CreateDatabase(context.Background(), db.CreateDatabaseParams{
		ProjectID: r.proj, Slug: slug, Kind: "postgres", Version: "18", MemoryMb: 64, CpuMillis: 100, DiskQuotaMb: 128, CreatedVia: "panel",
	})
	if err != nil {
		t.Fatal(err)
	}
	m, err := r.provisionRow(img, network, row.ID)
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", "-v", m.container).Run()
		_ = exec.Command("docker", "volume", "rm", "-f", m.volume).Run()
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (r *runEnv) siblingSurvives(t *testing.T, s provisioned, source uuid.UUID, sourceContainer string) {
	t.Helper()
	if !r.rowExists(t, s.id) || !r.containerExists(s.container) || !r.volumeExists(s.volume) {
		t.Errorf("the sibling database %s was touched by a cleanup", s.slug)
	}
	if !r.rowExists(t, source) || !r.containerExists(sourceContainer) {
		t.Error("the source database was touched by a cleanup")
	}
}

func (r *runEnv) clearScratch(t *testing.T) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), `DELETE FROM databases WHERE slug LIKE '%-restore-%'`); err != nil {
		t.Fatal(err)
	}
}

func (r *runEnv) rowExists(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	return testdb.Count(t, r.pool, `SELECT 1 FROM databases WHERE id=$1`, id) == 1
}

func (r *runEnv) containerExists(name string) bool {
	return exec.Command("docker", "inspect", "--type", "container", name).Run() == nil
}

func (r *runEnv) volumeExists(name string) bool {
	return exec.Command("docker", "volume", "inspect", name).Run() == nil
}

func (r *runEnv) removedAudits(t *testing.T, rid uuid.UUID, want int) {
	t.Helper()
	if n := testdb.Count(t, r.pool, `SELECT 1 FROM audit_log WHERE action='backup.restore_scratch_removed' AND metadata->>'restore_id' = $1`, rid.String()); n != want {
		t.Errorf("%d backup.restore_scratch_removed audit rows, want %d", n, want)
	}
}

// expectCleanFailure checks the end state of a restore that used up its attempts
// (or stopped at a failure that cannot change): the request says how many tries
// it made and that the scratch database was removed, every database it made is
// gone (row, container, volume), each removal is audited, and no key remains.
func (r *runEnv) expectCleanFailure(t *testing.T, rid uuid.UUID, prov *scratchProv, attempts int, code string) {
	t.Helper()
	got := r.restoreRow(t, rid)
	if got.Status != "failed" || got.Code != code || got.KeyLeft || got.Target != uuid.Nil {
		t.Fatalf("request: %+v", got)
	}
	if n := testdb.Count(t, r.pool, `SELECT 1 FROM restore_requests WHERE id=$1 AND attempt=$2 AND scratch_removed`, rid, attempts); n != 1 {
		t.Errorf("the request does not say %d attempts and a removed scratch database", attempts)
	}
	made := prov.all()
	if len(made) != attempts {
		t.Fatalf("%d scratch databases were made, want %d", len(made), attempts)
	}
	for _, m := range made {
		if r.rowExists(t, m.id) || r.containerExists(m.container) || r.volumeExists(m.volume) {
			t.Errorf("scratch database %s was left behind", m.slug)
		}
	}
	r.removedAudits(t, rid, attempts)
	if n := testdb.Count(t, r.pool, `SELECT 1 FROM audit_log WHERE action='backup.restore_failed' AND metadata->>'restore_id'=$1 AND metadata->>'code'=$2 AND (metadata->>'attempts')::int=$3`, rid.String(), code, attempts); n != 1 {
		t.Errorf("no backup.restore_failed audit row with code %s and %d attempts", code, attempts)
	}
	if n := testdb.Count(t, r.pool, `SELECT 1 FROM databases WHERE project_id=$1 AND status='deleting'`, r.proj); n != 0 {
		t.Errorf("%d databases stuck deleting", n)
	}
}

// The scratch database of a restore gets the configured name and role families
// like every other insert into databases.
func TestCreateScratchUsesTheConfiguredFamilies(t *testing.T) {
	prev := runtimenames.Get()
	runtimenames.Set(runtimenames.Names{DatabaseNamePrefix: "acme", DatabaseRolePrefix: "acme"})
	t.Cleanup(func() { runtimenames.Set(prev) })
	r := newRunEnv(t, &dockerx.Fake{})
	row, err := r.svc.insertScratch(context.Background(), db.CreateDatabaseParams{
		ProjectID: r.proj, Slug: "main-restore-abcd1234", Kind: "postgres", Version: "18",
		MemoryMb: 64, CpuMillis: 100, DiskQuotaMb: 128, CreatedVia: "panel",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(row.ContainerName.String, "acme-db-") || !strings.HasPrefix(row.VolumeName.String, "acme-dbdata-") || row.RolePrefix != "acme" {
		t.Fatalf("names %q %q role %q", row.ContainerName.String, row.VolumeName.String, row.RolePrefix)
	}
}
