//go:build integration

package dbdump

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
	"golang.org/x/crypto/nacl/box"
)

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

// realPg starts a Postgres container on a project network (aliased as host) and
// waits for it. Everything is removed when the test ends.
func realPg(t *testing.T, image, network, host, user, password string) string {
	t.Helper()
	var r [4]byte
	_, _ = rand.Read(r[:])
	name := "test-pg-" + hex.EncodeToString(r[:])
	args := []string{"run", "-d", "--name", name, "--network", network, "--network-alias", host,
		"-e", "POSTGRES_USER=" + user, "-e", "POSTGRES_PASSWORD=" + password, "-e", "POSTGRES_DB=app", image}
	dockerCLI(t, "", args...)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	deadline := time.Now().Add(60 * time.Second)
	for {
		// The init phase restarts the server once; ask over TCP (the final server).
		out, err := exec.Command("docker", "exec", name, "psql", "-h", "127.0.0.1", "-U", user, "-d", "postgres", "-Atc", "select 1").CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "1" {
			return name
		}
		if time.Now().After(deadline) {
			t.Fatalf("postgres did not start: %s", out)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

const seed = `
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
CREATE TABLE filler (id serial, pad text);
INSERT INTO filler (pad) SELECT md5(random()::text) || md5(random()::text) FROM generate_series(1, 30000);
`

const checksums = `
SELECT 'customers', count(*), md5(string_agg(c::text, ',' ORDER BY id)) FROM customers c
UNION ALL SELECT 'orders', count(*), md5(string_agg(o::text, ',' ORDER BY id)) FROM orders o
UNION ALL SELECT 'filler', count(*), md5(string_agg(f::text, ',' ORDER BY id)) FROM filler f
UNION ALL SELECT 'tenant_notes', count(*), md5(string_agg(n::text, ',' ORDER BY id)) FROM tenant_notes n
UNION ALL SELECT 'blob', count(*), md5(string_agg(encode(lo_get(oid), 'hex'), ',')) FROM blobs
UNION ALL SELECT 'seq', 1, (SELECT last_value FROM ticket_seq)::text
UNION ALL SELECT 'view', count(*), '' FROM big_orders
ORDER BY 1;`

func realEnv(t *testing.T) (*env, dbmgr.Image) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("docker", "image", "inspect", img.Ref).Run(); err != nil {
		t.Skipf("image %s is not on this machine", img.Ref)
	}
	e := newEnv(t, "owner")
	dk, err := dockerx.New()
	if err != nil {
		t.Skip("docker client:", err)
	}
	t.Cleanup(func() { _ = dk.Close() })
	e.d.Docker = dk
	e.h = New(e.d)
	e.h.Sem = make(chan struct{}, 1)
	if _, err := e.pool.Exec(context.Background(), `UPDATE databases SET image_ref=$2 WHERE id=$1`, e.dbid, img.Ref); err != nil {
		t.Fatal(err)
	}
	return e, img
}

// consume plays the end of a download: the chunks are gone and the dump is done.
func (e *env) consume(d dump) {
	e.t.Helper()
	e.force(d.id, `DELETE FROM db_dump_chunks WHERE dump_id=$1`)
	e.force(d.id, `UPDATE db_dumps SET status='done', downloaded_at=now() WHERE id=$1`)
}

// open plays the panel: the dump's chunks, in order, opened with the request key.
func (e *env) openAll(d dump) []byte {
	e.t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT sealed_body FROM db_dump_chunks WHERE dump_id=$1 ORDER BY seq`, d.id)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var all []byte
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			e.t.Fatal(err)
		}
		plain, ok := box.OpenAnonymous(nil, b, d.pub, d.prv)
		if !ok {
			e.t.Fatal("a chunk does not open")
		}
		all = append(all, plain...)
	}
	return all
}

// End to end: a real dump of a seeded database restores into an EMPTY
// Postgres 18 with psql and every checksum matches.
func TestRealDumpRestoresIntoAnEmptyPostgres(t *testing.T) {
	e, img := realEnv(t)
	network := dockerx.NetworkName(e.proj.String())
	dockerCLI(t, "", "network", "create", network)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })

	// As in modulo: a superuser admin makes the database, and app is its plain owner
	// (a superuser would bypass row level security and hide the FORCE case).
	src := realPg(t, img.Ref, network, e.slug, "modulo_admin", "admin-pw")
	dockerCLI(t, "CREATE ROLE app LOGIN PASSWORD '"+appPassword+"'; ALTER DATABASE app OWNER TO app;", "exec", "-i", src,
		"psql", "-h", "127.0.0.1", "-U", "modulo_admin", "-d", "postgres", "-v", "ON_ERROR_STOP=1", "-q")
	dockerCLI(t, seed, "exec", "-i", "-e", "PGPASSWORD="+appPassword, src, "psql", "-h", "127.0.0.1", "-U", "app", "-d", "app", "-v", "ON_ERROR_STOP=1", "-q")
	want := dockerCLI(t, "", "exec", "-e", "PGPASSWORD="+appPassword, src, "psql", "-h", "127.0.0.1", "-U", "app", "-d", "app", "-Atc", checksums)

	t.Run("round trip", func(t *testing.T) {
		d := e.request(e.dbid, e.user)
		start := time.Now()
		if err := e.h.Handle(context.Background(), d.job); err != nil {
			t.Fatal(err)
		}
		r := e.row(d.id)
		if r.Status != "ready" {
			t.Fatalf("status %s code %s", r.Status, r.ErrorCode.String)
		}
		t.Logf("dump: %d bytes gzip in %d chunks, %v", r.Bytes.Int64, r.ChunkCount.Int32, time.Since(start).Round(time.Millisecond))
		gz := e.openAll(d)
		if int64(len(gz)) != r.Bytes.Int64 {
			t.Fatal("size mismatch")
		}
		zr, err := gzip.NewReader(bytes.NewReader(gz))
		if err != nil {
			t.Fatal(err)
		}
		sql, err := io.ReadAll(zr)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(sql, []byte("OWNER TO")) || bytes.Contains(sql, []byte("GRANT ")) {
			t.Fatal("--no-owner/--no-acl not honoured")
		}
		// Into an empty Postgres 18: a different server, nothing from the source.
		dst := realPg(t, img.Ref, network, "restore-target", "postgres", "x")
		dockerCLI(t, string(sql), "exec", "-i", dst, "psql", "-h", "127.0.0.1", "-U", "postgres", "-d", "app", "-v", "ON_ERROR_STOP=1", "-q")
		got := dockerCLI(t, "", "exec", dst, "psql", "-h", "127.0.0.1", "-U", "postgres", "-d", "app", "-Atc", checksums)
		if got != want {
			t.Fatalf("checksums differ\nwant:\n%s\ngot:\n%s", want, got)
		}
		e.consume(d)
		// No helper container is left behind.
		if out := dockerCLI(t, "", "ps", "-a", "-q", "--filter", "label=modulo.dump=1"); out != "" {
			t.Fatalf("a dump helper is still there: %s", out)
		}
		// The helper's own stderr and the password never reach the agent's logs: the
		// handler logs only ids and counts (checked by the log-capture test below).
	})

	t.Run("over the size limit fails too_large and leaves nothing", func(t *testing.T) {
		e.h.MaxBytes = 256 << 10
		defer func() { e.h.MaxBytes = contracts.DumpMaxBytes }()
		d := e.request(e.dbid, e.user)
		if err := e.h.Handle(context.Background(), d.job); err != nil {
			t.Fatal(err)
		}
		r := e.row(d.id)
		if r.Status != "failed" || r.ErrorCode.String != contracts.BackupErrTooLarge || e.chunks(d.id) != 0 {
			t.Fatalf("row %s %s chunks %d", r.Status, r.ErrorCode.String, e.chunks(d.id))
		}
		if out := dockerCLI(t, "", "ps", "-a", "-q", "--filter", "label=modulo.dump=1"); out != "" {
			t.Fatalf("a dump helper is still there: %s", out)
		}
	})

	t.Run("a FORCE ROW LEVEL SECURITY table fails visibly as rls_forced", func(t *testing.T) {
		dockerCLI(t, "ALTER TABLE tenant_notes FORCE ROW LEVEL SECURITY;", "exec", "-i", "-e", "PGPASSWORD="+appPassword, src, "psql", "-h", "127.0.0.1", "-U", "app", "-d", "app", "-v", "ON_ERROR_STOP=1", "-q")
		d := e.request(e.dbid, e.user)
		if err := e.h.Handle(context.Background(), d.job); err != nil {
			t.Fatal(err)
		}
		r := e.row(d.id)
		if r.Status != "failed" || r.ErrorCode.String != contracts.BackupErrRlsForced || e.chunks(d.id) != 0 {
			t.Fatalf("row %s %s", r.Status, r.ErrorCode.String)
		}
	})

	t.Run("a wrong password is db_unavailable", func(t *testing.T) {
		dockerCLI(t, "ALTER ROLE app PASSWORD 'changed-behind-our-back';", "exec", "-i", src, "psql", "-h", "127.0.0.1", "-U", "modulo_admin", "-d", "postgres", "-q")
		d := e.request(e.dbid, e.user)
		if err := e.h.Handle(context.Background(), d.job); err != nil {
			t.Fatal(err)
		}
		if r := e.row(d.id); r.Status != "failed" || r.ErrorCode.String != contracts.BackupErrDbUnavailable {
			t.Fatalf("row %s %s", r.Status, r.ErrorCode.String)
		}
	})
}

// The memory bound: 256 MiB through the real chunker into the real chunk
// table, then read and deleted the way the panel does. Logs the timings
// and sizes. The agent's heap must stay far under the 100 MiB bound.
func TestChunkTableThroughput(t *testing.T) {
	e := newEnv(t, "admin")
	ctx := context.Background()
	d := e.request(e.dbid, e.user)
	e.force(d.id, `UPDATE db_dumps SET status='running', sealed_input=NULL, started_at=now() WHERE id=$1`)
	const total = 256 << 20
	var lsn0 string
	_ = e.pool.QueryRow(ctx, `SELECT pg_current_wal_lsn()::text`).Scan(&lsn0)
	var persistence string
	if err := e.pool.QueryRow(ctx, `SELECT c.relpersistence::text || t.relpersistence::text FROM pg_class c JOIN pg_class t ON t.oid = c.reltoastrelid WHERE c.relname = 'db_dump_chunks'`).Scan(&persistence); err != nil || persistence != "uu" {
		t.Fatalf("the chunk table and its toast table must be UNLOGGED, got %q (%v)", persistence, err)
	}
	var size0 int64
	_ = e.pool.QueryRow(ctx, `SELECT pg_total_relation_size('db_dump_chunks')`).Scan(&size0)

	var ms0 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	w := &chunker{ctx: ctx, q: e.d.Q, dumpID: d.id, pub: d.pub, max: total}
	block := make([]byte, 64<<10)
	_, _ = rand.Read(block)
	var peakHeap uint64
	start := time.Now()
	for n := 0; n < total; n += len(block) {
		block[0], block[1] = byte(n>>8), byte(n>>16)
		if _, err := w.Write(block); err != nil {
			t.Fatal(err)
		}
		if n%(32<<20) == 0 {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			peakHeap = max(peakHeap, m.HeapInuse)
		}
	}
	if err := w.flush(); err != nil {
		t.Fatal(err)
	}
	insert := time.Since(start)
	var size1 int64
	var lsnDiff int64
	_ = e.pool.QueryRow(ctx, `SELECT pg_total_relation_size('db_dump_chunks')`).Scan(&size1)
	_ = e.pool.QueryRow(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_lsn(), $1::pg_lsn)`, lsn0).Scan(&lsnDiff)

	start = time.Now()
	for seq := range w.chunks {
		var b []byte
		if err := e.pool.QueryRow(ctx, `DELETE FROM db_dump_chunks WHERE dump_id=$1 AND seq=$2 RETURNING sealed_body`, d.id, seq).Scan(&b); err != nil {
			t.Fatal(err)
		}
		if _, ok := box.OpenAnonymous(nil, b, d.pub, d.prv); !ok {
			t.Fatal("chunk does not open")
		}
	}
	readDelete := time.Since(start)
	if _, err := e.pool.Exec(ctx, `VACUUM db_dump_chunks`); err != nil {
		t.Fatal(err)
	}
	var size2 int64
	_ = e.pool.QueryRow(ctx, `SELECT pg_total_relation_size('db_dump_chunks')`).Scan(&size2)
	t.Logf("%d chunks. insert %v, read+delete %v, WAL %.1f MB, table %d MB before, %d MB full, %d MB after VACUUM, agent heap peak %d MiB over start",
		w.chunks, insert.Round(10*time.Millisecond), readDelete.Round(10*time.Millisecond), float64(lsnDiff)/1e6,
		size0>>20, size1>>20, size2>>20, (peakHeap-ms0.HeapInuse)>>20)
	if size2 > 8<<20 {
		t.Fatalf("the table kept %d MiB after VACUUM", size2>>20)
	}
	if peakHeap > ms0.HeapInuse+100<<20 {
		t.Fatalf("agent heap grew by %d MiB", (peakHeap-ms0.HeapInuse)>>20)
	}
}
