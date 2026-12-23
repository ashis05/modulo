//go:build integration

package backup

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/queue"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// backup_prefix_move against a real MinIO and a real database, through the real
// queue (so the platform-admin check is the real one).
func TestBackupPrefixMoveJob(t *testing.T) {
	e, _ := newJobEnv(t)
	e.svc.DB, e.svc.Pool = db.New(e.pool), e.pool
	pa := testdb.Project(t, e.pool, "pa")
	admin := testdb.User(t, e.pool, true)
	dev := testdb.User(t, e.pool, false)
	testdb.Member(t, e.pool, pa, dev, "owner")
	e.target(t, pa, e.srv.SecretKey, testBucket)
	ctx := context.Background()
	// A target saved with another prefix.
	if _, err := e.pool.Exec(ctx, `UPDATE project_backup_targets SET prefix = 'src/' WHERE project_id = $1`, pa); err != nil {
		t.Fatal(err)
	}

	st := e.srv.store(t, testBucket)
	keys := []string{"src/pa/db1/a.age", "src/pa/db1/b.age", "src/system/c.age"}
	for i, k := range keys {
		if _, err := st.Put(ctx, k, bytes.NewReader(bytes.Repeat([]byte{byte(i + 1)}, 100+i)), map[string]string{"modulo-kind": "x"}); err != nil {
			t.Fatal(err)
		}
	}
	e.run(t, queue.Handlers{string(contracts.JobBackupPrefixMove): e.svc.PrefixMove})
	pl := fmt.Sprintf(`{"scope":"project","project_id":%q,"to_prefix":"modulo/"}`, pa)

	t.Run("a project owner cannot queue it", func(t *testing.T) {
		id := testdb.Job(t, e.pool, "backup_prefix_move", pl, &pa, &dev)
		r := waitJob(t, e.pool, id, "failed")
		if r.Error != "forbidden" {
			t.Fatalf("job: %+v", r)
		}
		var prefix string
		_ = e.pool.QueryRow(ctx, `SELECT prefix FROM project_backup_targets WHERE project_id=$1`, pa).Scan(&prefix)
		if prefix != "src/" {
			t.Fatalf("prefix %q", prefix)
		}
	})

	t.Run("a platform admin moves the target: copies, same bytes and metadata, old objects stay", func(t *testing.T) {
		id := testdb.Job(t, e.pool, "backup_prefix_move", pl, &pa, &admin)
		waitJob(t, e.pool, id, "succeeded")
		var prefix string
		_ = e.pool.QueryRow(ctx, `SELECT prefix FROM project_backup_targets WHERE project_id=$1`, pa).Scan(&prefix)
		if prefix != "modulo/" {
			t.Fatalf("prefix %q", prefix)
		}
		for _, k := range keys[:2] {
			nk := "modulo/" + k[len("src/"):]
			if _, err := st.Stat(ctx, k); err != nil {
				t.Errorf("source object %s is gone: %v", k, err)
			}
			a, err := st.Head(ctx, k)
			b, err2 := st.Head(ctx, nk)
			if err != nil || err2 != nil || !sameObject(a, b) {
				t.Errorf("%s: %+v %+v %v %v", nk, a, b, err, err2)
			}
		}
		// The object under another folder of the same old prefix moves too: the move is per prefix, not per project.
		if _, err := st.Stat(ctx, "modulo/system/c.age"); err != nil {
			t.Errorf("a whole-prefix move copies everything under it: %v", err)
		}
	})

	t.Run("running it again is a no-op", func(t *testing.T) {
		before, _ := st.List(ctx, "", 0)
		id := testdb.Job(t, e.pool, "backup_prefix_move", pl, &pa, &admin)
		waitJob(t, e.pool, id, "succeeded")
		after, _ := st.List(ctx, "", 0)
		if len(before) != len(after) {
			t.Fatalf("%d -> %d objects", len(before), len(after))
		}
	})

	t.Run("a prefix inside the old one is refused for good", func(t *testing.T) {
		bad := fmt.Sprintf(`{"scope":"project","project_id":%q,"to_prefix":"modulo/x/"}`, pa)
		id := testdb.Job(t, e.pool, "backup_prefix_move", bad, &pa, &admin)
		waitJob(t, e.pool, id, "failed")
	})
}

// The same switch for the system scope, and the key rewrite, straight on the database.
func TestSwitchPrefixRewritesKeysInOneTransaction(t *testing.T) {
	e, _ := newJobEnv(t)
	e.svc.DB, e.svc.Pool = db.New(e.pool), e.pool
	ctx := context.Background()
	e.recip = newKey(t).Recipient().String()
	_, err := e.pool.Exec(ctx, `
		INSERT INTO system_backup_settings (endpoint, bucket, prefix, sealed_credentials, key_id,
		  age_recipient_db, age_recipient_keys, fingerprint_db, fingerprint_keys)
		VALUES ('https://s3.example.test', 'bucket-x', 'src/', $1, 'k', $2, $2, 'aaaaaaaaaaaa', 'aaaaaaaaaaaa')`,
		bytes.Repeat([]byte{1}, 60), e.recip)
	if err != nil {
		t.Fatalf("seed the system settings: %v", err)
	}
	for _, k := range []string{"src/system/db/1.age", "other/keep.age"} {
		_, err = e.pool.Exec(ctx, `INSERT INTO system_backups (kind, schedule_kind, status, run_id, object_key, size_bytes, sha256)
			VALUES ('db', 'manual', 'done', $1, $2, 1, decode(repeat('ab', 32), 'hex'))`, uuid.New(), k)
		if err != nil {
			t.Fatal(err)
		}
	}
	n, err := poolMover{e.svc}.SwitchPrefix(ctx, contracts.BackupMoveSystem, uuid.Nil, "src/", "modulo/")
	if err != nil || n != 1 {
		t.Fatalf("rewrote %d: %v", n, err)
	}
	var got []string
	rows, _ := e.pool.Query(ctx, `SELECT object_key FROM system_backups ORDER BY object_key`)
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		got = append(got, k)
	}
	if fmt.Sprint(got) != "[modulo/system/db/1.age other/keep.age]" {
		t.Fatalf("keys %v", got)
	}
	// A stale "from" changes nothing and says so.
	if _, err := (poolMover{e.svc}).SwitchPrefix(ctx, contracts.BackupMoveSystem, uuid.Nil, "src/", "zzz/"); err == nil {
		t.Fatal("a switch from a prefix that is no longer the saved one must fail")
	}
	var prefix string
	_ = e.pool.QueryRow(ctx, `SELECT prefix FROM system_backup_settings`).Scan(&prefix)
	if prefix != "modulo/" {
		t.Fatalf("prefix %q", prefix)
	}
}
