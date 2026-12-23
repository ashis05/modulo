//go:build integration

package dbbrowser

// End to end: the real Docker client, the real modulo-dbq image and a real
// Postgres container on a throwaway proj_<id> network. Needs
//   docker build -f agent/Dockerfile.dbq -t test-q-dbq:test .
//   DBQ_E2E_IMAGE=test-q-dbq:test go test -tags integration ./internal/dbbrowser -run E2E
// Local objects are named test-q-e2e-*; cleanup removes only those.

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

func sh(t *testing.T, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("docker", args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("docker %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestE2ERealDockerRealHelperRealPostgres(t *testing.T) {
	image := os.Getenv("DBQ_E2E_IMAGE")
	if image == "" {
		t.Skip("DBQ_E2E_IMAGE not set")
	}
	ctx := context.Background()
	dk, err := dockerx.New()
	if err != nil {
		t.Skip("no docker")
	}
	e := newEnv(t, "admin")
	e.d.Docker = dk
	e.d.Config.DBQImage = image
	e.h = New(e.d)
	e.h.Poll = 100 * time.Millisecond
	var admins []string
	e.h.Admin = func(_ context.Context, _ deps.Deps, _ db.Database, script string) (string, error) {
		admins = append(admins, script)
		return "", nil
	}

	// the real roles from testdata/init.sql
	ro, _, _ := e.d.Secrets.SealOwn([]byte("ropw"))
	rw, _, _ := e.d.Secrets.SealOwn([]byte("rwpw"))
	if _, err := e.pool.Exec(ctx, `UPDATE databases SET sealed_ro_password=$2, sealed_rw_password=$3 WHERE id=$1`, e.dbid, ro, rw); err != nil {
		t.Fatal(err)
	}
	netName := dockerx.NetworkName(e.proj.String())
	if _, err := dk.EnsureNetwork(ctx, dockerx.NetworkSpec{ProjectID: e.proj.String(), SubnetIndex: 231}); err != nil {
		t.Fatal(err)
	}
	pg := "test-q-e2e-pg"
	t.Cleanup(func() {
		_ = exec.Command("docker", "rm", "-f", pg).Run()
		_ = dk.RemoveNetwork(context.Background(), netName)
	})
	sh(t, "", "run", "-d", "--name", pg, "--network", netName, "--network-alias", e.slug,
		"-e", "POSTGRES_USER=modulo_admin", "-e", "POSTGRES_PASSWORD=adminpw", "--memory", "512m",
		"postgres:18-alpine", "-c", "client_connection_check_interval=2s")
	for i := 0; i < 60; i++ {
		if exec.Command("docker", "exec", pg, "pg_isready", "-U", "modulo_admin", "-h", "/var/run/postgresql").Run() == nil {
			break
		}
		time.Sleep(time.Second)
	}
	time.Sleep(2 * time.Second)
	initSQL, _ := os.ReadFile("../dbq/testdata/init.sql")
	sh(t, string(initSQL), "exec", "-i", pg, "psql", "-U", "modulo_admin", "-v", "ON_ERROR_STOP=1", "-q")
	sh(t, "", "exec", pg, "psql", "-U", "modulo_admin", "-d", "app", "-q", "-c",
		"ALTER SCHEMA public OWNER TO app; CREATE TABLE public.t (id int PRIMARY KEY, a text); ALTER TABLE public.t OWNER TO app; GRANT SELECT ON public.t TO modulo_ro")

	run := func(in contracts.DbRequestInput) (db.DbRequest, req, time.Duration) {
		r, job := e.submit(in, e.user)
		start := time.Now()
		var err error
		if in.Op.IsWrite() {
			err = e.h.Write(ctx, job)
		} else {
			err = e.h.Read(ctx, job)
		}
		if err != nil {
			t.Fatal(err)
		}
		return e.row(r.id), r, time.Since(start)
	}

	row, r, took := run(contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "select 40 + 2 as answer, current_user"})
	if row.Status != "done" || row.SealedInput != nil {
		t.Fatalf("read: %+v", row)
	}
	body, ok := e.result(r, r.prv, r.pub)
	if !ok || *body.Rows[0][0].V != "42" || *body.Rows[0][1].V != "modulo_ro" {
		t.Fatalf("result: %+v", body)
	}
	t.Logf("read request end to end (create helper, connect, query, seal, store): %s", took)

	// a second statement is refused by the server, inside the read-only transaction
	if row, _, _ := run(contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "select 1; insert into t values (1,'x')"}); row.Status != "failed" || row.ErrorCode.String != "sqlstate:42601" {
		t.Fatalf("multi: %+v", row)
	}
	if n := sh(t, "", "exec", pg, "psql", "-U", "modulo_admin", "-d", "app", "-Atc", "select count(*) from t"); n != "0" {
		t.Fatalf("a read request wrote: %s rows", n)
	}

	// write, plain DML: no REASSIGN
	row, _, _ = run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "insert into t values (1, 'x')", Confirm: "simple"})
	if row.Status != "done" || len(admins) != 0 {
		t.Fatalf("insert: %+v", row)
	}
	// destructive: refused until typed, then runs and reassigns
	if row, _, _ = run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "delete from t"}); row.ErrorCode.String != contracts.DbErrNeedsConfirm {
		t.Fatalf("delete: %+v", row)
	}
	row, _, _ = run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "delete from t", Confirm: "typed", TypedName: e.slug})
	if row.Status != "done" || len(admins) != 0 {
		t.Fatalf("typed delete: %+v admins=%d", row, len(admins))
	}
	row, _, _ = run(contracts.DbRequestInput{Op: contracts.DbOpPgExec, SQL: "create table made (a int)", Confirm: "typed", TypedName: e.slug})
	if row.Status != "done" || len(admins) != 1 {
		t.Fatalf("typed ddl: %+v admins=%d", row, len(admins))
	}
	if o := sh(t, "", "exec", pg, "psql", "-U", "modulo_admin", "-d", "app", "-Atc", "select tableowner from pg_tables where tablename='made'"); o != "app" {
		t.Fatalf("table made by modulo_rw is owned by %q, want app", o)
	}

	// table browser and schema through the real path
	row, r, _ = run(contracts.DbRequestInput{Op: contracts.DbOpPgSchema})
	if b, ok := e.result(r, r.prv, r.pub); row.Status != "done" || !ok || len(b.Schema) != 2 {
		t.Fatalf("schema: %+v", row)
	}

	// cancel: the query really stops
	rc, job := e.submit(contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: "select pg_sleep(60)"}, e.user)
	done := make(chan error, 1)
	go func() { done <- e.h.Read(ctx, job) }()
	time.Sleep(2500 * time.Millisecond)
	if n := sh(t, "", "exec", pg, "psql", "-U", "modulo_admin", "-d", "app", "-Atc", "select count(*) from pg_stat_activity where usename='modulo_ro' and query like '%pg_sleep(60)%' and state='active'"); n != "1" {
		t.Fatalf("expected the sleeping query, got %s", n)
	}
	cancelAt := time.Now()
	_, _ = e.pool.Exec(ctx, `UPDATE db_requests SET cancel_requested = true WHERE id=$1`, rc.id)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if row := e.row(rc.id); row.Status != "cancelled" {
		t.Fatalf("cancel: %+v", row)
	}
	var gone bool
	for i := 0; i < 30 && !gone; i++ {
		gone = sh(t, "", "exec", pg, "psql", "-U", "modulo_admin", "-d", "app", "-Atc", "select count(*) from pg_stat_activity where query like '%pg_sleep(60)%' and state='active' and pid <> pg_backend_pid()") == "0"
		time.Sleep(200 * time.Millisecond)
	}
	if !gone {
		t.Fatal("the cancelled query is still running in Postgres")
	}
	t.Logf("cancel to query gone: %s", time.Since(cancelAt).Round(100*time.Millisecond))

	// no helper container is left behind
	if left := sh(t, "", "ps", "-a", "-q", "--filter", "label=modulo.dbq=1"); left != "" {
		t.Fatalf("helper containers left: %s", left)
	}
}
