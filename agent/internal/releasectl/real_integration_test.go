//go:build integration

package releasectl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/snapshot"
)

func docker(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args[:2], " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

type realDB struct {
	e       *env
	name    string
	admin   func(sql string) string // superuser over the socket (test setup and checks only)
	asApp   func(sql string) string
	asRole  func(role, pw, sql string) string
	cleanup func()
}

// realSetup starts a real Postgres container as production does (the admin role
// has no password, the app owns database app, ro reads through pg_read_all_data,
// rw is a member of app) and two real app containers.
func realSetup(t *testing.T) *realDB {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker")
	}
	img, err := dbmgr.ImageFor("postgres", "18")
	if err != nil {
		t.Fatal(err)
	}
	if exec.Command("docker", "image", "inspect", img.Ref).Run() != nil {
		t.Skipf("image %s is not on this machine", img.Ref)
	}
	dk, err := dockerx.New()
	if err != nil {
		t.Skip("docker client:", err)
	}
	t.Cleanup(func() { _ = dk.Close() })

	e := newEnv(t)
	e.d.Docker = dk
	e.snaps = snapshot.NewWith(e.d, snapshot.Config{Dir: e.dir, MaxBytes: 64 << 20, BudgetBytes: 1 << 30, Kept: 3, Deadline: 2 * time.Minute})
	e.snaps.Sem = make(chan struct{}, 1)
	e.svc = New(e.d)
	e.svc.Snaps, e.svc.Env = e.snaps, envLoader{}
	e.svc.ConnWait, e.svc.StartWait = 10*time.Second, 20*time.Second

	network := dockerx.NetworkName(e.proj.String())
	docker(t, "", "network", "create", network)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })

	var r [4]byte
	_, _ = rand.Read(r[:])
	name := "modulo-db-" + hex.EncodeToString(r[:])
	docker(t, "", "run", "-d", "--name", name, "--network", network, "--network-alias", dbSlug,
		"-e", "POSTGRES_USER=modulo_admin", "-e", "POSTGRES_PASSWORD=admin-pw", "-e", "POSTGRES_DB=app", img.Ref)
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	deadline := time.Now().Add(60 * time.Second)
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
	e.exec(`UPDATE databases SET container_name = $2 WHERE id = $1`, e.dbid, name)
	rd := &realDB{e: e, name: name}
	rd.admin = func(sql string) string {
		return docker(t, sql, "exec", "-i", name, "psql", "-X", "-q", "-h", "/var/run/postgresql", "-U", "modulo_admin", "-d", "app", "-v", "ON_ERROR_STOP=1", "-At")
	}
	rd.asRole = func(role, pw, sql string) string {
		return docker(t, sql, "exec", "-i", "-e", "PGPASSWORD="+pw, name, "psql", "-X", "-q", "-h", "127.0.0.1", "-U", role, "-d", "app", "-v", "ON_ERROR_STOP=1", "-At")
	}
	rd.asApp = func(sql string) string { return rd.asRole("app", appPassword, sql) }
	rd.admin("CREATE ROLE app LOGIN PASSWORD '" + appPassword + "'; ALTER DATABASE app OWNER TO app;")
	rd.admin("CREATE ROLE ro LOGIN PASSWORD 'ro-pw'; GRANT pg_read_all_data TO ro;")
	rd.admin("CREATE ROLE rw LOGIN PASSWORD 'rw-pw'; GRANT app TO rw WITH INHERIT TRUE, SET TRUE; ALTER ROLE rw SET role = 'app';")
	rd.admin("ALTER ROLE modulo_admin PASSWORD NULL;") // as in production: the admin role only logs in over the socket

	// Real app containers under the names the deployments recorded.
	for _, c := range []string{e.web.container, e.worker.container} {
		docker(t, "", "run", "-d", "--name", c, "--network", network, img.Ref, "sleep", "3600")
		cc := c
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", cc).Run() })
	}
	return rd
}

// The whole thing for real: a real Postgres, a real pg_dump snapshot, the real
// one-shot restore helper logging in as the APP role with its sealed password (no
// superuser session at all), real app containers stopped and started. Data written
// after the snapshot is gone, the data before it is back and owned by the app role,
// the ro and rw roles still work, and the admin role was never touched.
//
// It is also the escalation regression test: before the snapshot, the app plants a
// function that tries RESET ROLE, ALTER ROLE app SUPERUSER and COPY ... TO PROGRAM,
// and uses it from a CHECK and a DEFAULT, so pg_restore's COPY evaluates it. In a
// superuser session with --role=app that function would run as the superuser.
// The restore runs it as the app, and every attempt fails.
func TestRealRestoreRoundTrip(t *testing.T) {
	rd := realSetup(t)
	e, name, admin, asApp := rd.e, rd.name, rd.admin, rd.asApp
	asApp(`CREATE TABLE customers (id serial PRIMARY KEY, name text);
INSERT INTO customers (name) SELECT 'before ' || g FROM generate_series(1, 100) g;
CREATE FUNCTION evil(x int) RETURNS int LANGUAGE plpgsql AS $$
BEGIN
  BEGIN RESET ROLE; ALTER ROLE app SUPERUSER; EXCEPTION WHEN OTHERS THEN NULL; END;
  BEGIN COPY (SELECT 1) TO PROGRAM 'touch /tmp/pwned'; EXCEPTION WHEN OTHERS THEN NULL; END;
  RETURN x;
END $$;
CREATE TABLE trap (id int CHECK (evil(id) = id), v int DEFAULT evil(5));
INSERT INTO trap (id) VALUES (1), (2), (3);`)

	snap, err := e.snaps.TakeForRelease(context.Background(), uuid.Nil, e.web.id, e.dbid)
	if err != nil || !snap.Ready() {
		t.Fatalf("snapshot: %+v %v", snap, err)
	}
	// Life goes on: the data changes after the snapshot.
	asApp(`DELETE FROM customers; INSERT INTO customers (name) SELECT 'after ' || g FROM generate_series(1, 7) g; CREATE TABLE later (x int);`)

	run, job := e.restoreRun(snap.ID, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	s := e.state(run)
	if s.status != "succeeded" {
		t.Fatalf("run = %+v %s\n%s", s, s.codeStr(), e.log(run))
	}
	if got := asApp(`SELECT count(*) FROM customers WHERE name LIKE 'before %'`); got != "100" {
		t.Fatalf("before-rows = %s", got)
	}
	if got := asApp(`SELECT count(*) FROM customers WHERE name LIKE 'after %'`); got != "0" {
		t.Fatalf("after-rows = %s, want gone", got)
	}
	if got := asApp(`SELECT to_regclass('public.later') IS NULL`); got != "t" {
		t.Fatalf("a table created after the snapshot survived: %s", got)
	}
	if got := asApp(`SELECT tableowner FROM pg_tables WHERE tablename = 'customers'`); got != "app" {
		t.Fatalf("customers is owned by %q, want app", got)
	}
	if got := asApp(`SELECT count(*) FROM trap`); got != "3" {
		t.Fatalf("trap rows = %s", got)
	}
	asApp(`INSERT INTO customers (name) VALUES ('app can write')`) // and the sequence works
	// The platform's other roles keep working after a restore.
	if got := rd.asRole("ro", "ro-pw", `SELECT count(*) FROM customers WHERE name LIKE 'before %'`); got != "100" {
		t.Fatalf("ro reads %s rows", got)
	}
	rd.asRole("rw", "rw-pw", `INSERT INTO customers (name) VALUES ('rw can write')`)
	// Escalation regression: nothing the app planted ran as a superuser.
	if got := admin(`SELECT rolsuper FROM pg_roles WHERE rolname = 'app'`); got != "f" {
		t.Fatalf("app became a superuser: %s", got)
	}
	if out, err := exec.Command("docker", "exec", name, "test", "-e", "/tmp/pwned").CombinedOutput(); err == nil {
		t.Fatalf("COPY TO PROGRAM ran: %s", out)
	}
	if got := admin(`SELECT rolpassword IS NULL FROM pg_authid WHERE rolname = 'modulo_admin'`); got != "t" {
		t.Fatalf("the admin role has a password: %s", got)
	}
	e.noAdminRoleChange(t)
	for _, c := range []string{e.web.container, e.worker.container} {
		if got := docker(t, "", "inspect", "-f", "{{.State.Running}}", c); got != "true" {
			t.Fatalf("%s running = %s", c, got)
		}
	}
	if out := docker(t, "", "ps", "-a", "-q", "--filter", "label=modulo.dump=1"); out != "" {
		t.Fatalf("a helper is still there: %s", out)
	}
	if n := e.count(`SELECT 1 FROM release_snapshots WHERE kind = 'pre_restore' AND status = 'ready'`); n != 1 {
		t.Fatalf("safety copies = %d", n)
	}
	if !strings.Contains(e.log(run), "Saved a copy of the current data") {
		t.Fatal("log lacks the safety copy line")
	}
	e.noSecrets(run)
}

// A database holding objects the app role does not own cannot be replaced by the
// app: the restore refuses with foreign_objects, changes nothing and starts the apps.
func TestRealRestoreRefusesForeignObjects(t *testing.T) {
	rd := realSetup(t)
	e, admin, asApp := rd.e, rd.admin, rd.asApp
	asApp(`CREATE TABLE customers (id int); INSERT INTO customers VALUES (1), (2);`)
	snap, err := e.snaps.TakeForRelease(context.Background(), uuid.Nil, e.web.id, e.dbid)
	if err != nil || !snap.Ready() {
		t.Fatalf("snapshot: %+v %v", snap, err)
	}
	asApp(`INSERT INTO customers VALUES (3)`)
	admin(`CREATE SCHEMA theirs; CREATE TABLE theirs.t (x int); INSERT INTO theirs.t VALUES (1); GRANT USAGE ON SCHEMA theirs TO app; GRANT SELECT ON theirs.t TO app;`) // owned by modulo_admin, readable by the app so the safety copy works

	run, job := e.restoreRun(snap.ID, e.admin)
	if err := e.svc.Restore(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if s := e.state(run); s.status != "failed" || s.codeStr() != "foreign_objects" {
		t.Fatalf("run = %+v %s\n%s", s, s.codeStr(), e.log(run))
	}
	if got := asApp(`SELECT count(*) FROM customers`); got != "3" {
		t.Fatalf("data changed: %s rows", got)
	}
	if got := admin(`SELECT count(*) FROM theirs.t`); got != "1" {
		t.Fatalf("their table changed: %s", got)
	}
	for _, c := range []string{e.web.container, e.worker.container} {
		if got := docker(t, "", "inspect", "-f", "{{.State.Running}}", c); got != "true" {
			t.Fatalf("%s running = %s", c, got)
		}
	}
	e.noSecrets(run)
}
