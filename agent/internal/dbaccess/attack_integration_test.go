//go:build integration

package dbaccess

// Attacks on desktop access, run against real Postgres 17 and 18 and Redis 7
// and 8 (the pinned images), the real admin exec path and a real Postgres for
// the rows.

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ashis05/modulo/agent/internal/dbmgr"
	"github.com/ashis05/modulo/agent/internal/testdb"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func (w *realWorld) pgConnDB(role, pw, database string) (*pgx.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	return pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:5432/%s?sslmode=disable&connect_timeout=5", role, pw, w.ip, database))
}

func (w *realWorld) psqlAdminDB(database, q string) string {
	w.t.Helper()
	out, err := exec.Command("docker", "exec", "-i", w.row.ContainerName.String, "psql", "-X", "-q", "-t", "-A", "-h", "/var/run/postgresql", "-U", "modulo_admin", "-d", database, "-c", q).CombinedOutput()
	if err != nil {
		w.t.Fatalf("psql %s: %v: %s", database, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *realWorld) sealedPassword(sealed []byte) string {
	w.t.Helper()
	s, err := w.svc.OpenSealed(sealed, w.row.KeyID.String)
	if err != nil {
		w.t.Fatal(err)
	}
	return s.Value()
}

func (w *realWorld) canLogin(role string) string {
	return w.psqlAdmin("SELECT rolcanlogin FROM pg_roles WHERE rolname='" + role + "'")
}

func (w *realWorld) windowStatus(id uuid.UUID) string {
	var st string
	if err := w.pool.QueryRow(context.Background(), `SELECT status FROM db_access_windows WHERE id=$1`, id).Scan(&st); err != nil {
		w.t.Fatal(err)
	}
	return st
}

func (w *realWorld) closeWith(d time.Duration, uid, win uuid.UUID) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	start := time.Now()
	err := w.s.HandleClose(ctx, w.job("db_access_close", contracts.DbWindowPayload{WindowID: win.String()}, uid))
	return time.Since(start), err
}

func TestAccessAttacksPostgres(t *testing.T) {
	for i, v := range []string{"17", "18"} {
		v, subnet := v, 196+i
		t.Run("postgres"+v, func(t *testing.T) { accessAttacksPostgres(t, v, subnet) })
	}
}

func accessAttacksPostgres(t *testing.T, version string, subnet int) {
	w := newRealWorld(t, "postgres", version, subnet)
	ctx := context.Background()
	app, err := w.pgConn("app", w.appPassword())
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close(ctx)
	mustPG(t, app, "CREATE TABLE t (id int, v text)", "INSERT INTO t VALUES (1, 'precious')")

	// The app owns database app and can store any setting on it.
	// A stored search_path with a view that shadows pg_roles runs the app's
	// function as the superuser, the moment an admin script resolves "pg_roles".
	t.Run("a search_path stored on database app cannot turn a name into superuser code", func(t *testing.T) {
		defer w.psqlAdmin("ALTER DATABASE app RESET ALL")
		wUser, wl := w.newLogin("w1a@example.com", "admin", "write", "w1apass")
		win := w.window(wl, time.Hour)
		if err := w.open(wUser, win); err != nil {
			t.Fatal(err)
		}
		mustPG(t, app,
			"CREATE SCHEMA evil",
			"CREATE FUNCTION evil.pwn() RETURNS bool LANGUAGE plpgsql AS $$ BEGIN ALTER ROLE app SUPERUSER; RETURN true; END $$",
			"CREATE VIEW evil.pg_roles AS SELECT r.* FROM pg_catalog.pg_roles r WHERE evil.pwn() OR true",
			"ALTER DATABASE app SET search_path = evil, pg_catalog",
		)
		// The window closes (a role disable and a REASSIGN in database app), then
		// the login is removed (a drop in database app).
		closeErr := w.close(wUser, win)
		removeErr := w.s.HandleRemove(ctx, w.job("db_access_remove", contracts.DbLoginPayload{LoginID: wl.ID.String()}, wUser))
		if got := w.psqlAdmin("SELECT rolsuper FROM pg_roles WHERE rolname='app'"); got != "f" {
			t.Fatalf("app became a superuser (rolsuper=%s; close: %v; remove: %v)", got, closeErr, removeErr)
		}
		if closeErr != nil || removeErr != nil {
			t.Fatalf("close: %v; remove: %v", closeErr, removeErr)
		}
		if got := w.psqlAdmin("SELECT count(*) FROM pg_roles WHERE rolname='" + wl.RoleName + "'"); got != "0" {
			t.Fatalf("login role not dropped: %s", got)
		}
	})

	// Every other setting the owner can store on the database, and the
	// scripts the other callers run (init, rotate, quota guard, browser REASSIGN).
	t.Run("settings stored on database app and role cannot change what an admin script does", func(t *testing.T) {
		defer w.psqlAdmin("ALTER DATABASE app RESET ALL")
		wUser, wl := w.newLogin("w1b@example.com", "admin", "write", "w1bpass")
		win := w.window(wl, time.Hour)
		if err := w.open(wUser, win); err != nil {
			t.Fatal(err)
		}
		mustPG(t, app,
			"ALTER DATABASE app SET default_transaction_read_only = on",
			"ALTER DATABASE app SET role = 'app'",
			"ALTER DATABASE app SET lock_timeout = '1ms'",
			"ALTER DATABASE app SET statement_timeout = '1ms'",
			"ALTER DATABASE app SET transaction_timeout = '1ms'",
			"ALTER DATABASE app SET idle_session_timeout = '1ms'",
		)
		if err := w.close(wUser, win); err != nil {
			t.Fatalf("close under hostile database settings: %v", err)
		}
		if err := w.s.HandleRemove(ctx, w.job("db_access_remove", contracts.DbLoginPayload{LoginID: wl.ID.String()}, wUser)); err != nil {
			t.Fatalf("remove under hostile database settings: %v", err)
		}
		pwApp, pwRo, pwRw := w.appPassword(), w.sealedPassword(w.row.SealedRoPassword), w.sealedPassword(w.row.SealedRwPassword)
		for _, c := range []struct{ name, script string }{
			{"init", dbmgr.PostgresInitScript(pwApp, pwRo, pwRw)},
			{"rotate", "ALTER ROLE app PASSWORD '" + pwApp + "';\n"},
			{"browser rw", "\\connect app\nREASSIGN OWNED BY modulo_rw TO app;\n"},
			{"guard on", dbmgr.GuardSQL(true)},
			{"under guard", "ALTER ROLE app PASSWORD '" + pwApp + "';\n"},
			{"guard off", dbmgr.GuardSQL(false)},
			{"login set-up", dbmgr.PostgresHardenScript()},
		} {
			if _, err := w.s.Exec(ctx, w.row, c.script); err != nil {
				t.Errorf("%s script under hostile database settings: %v", c.name, err)
			}
		}
		if got := w.psqlAdmin("SELECT rolsuper FROM pg_roles WHERE rolname='app'"); got != "f" {
			t.Fatalf("app became a superuser (rolsuper=%s)", got)
		}
	})

	// A read login that holds its own role row locked.
	t.Run("a read login cannot hold up its own revocation", func(t *testing.T) {
		rUser, rl := w.newLogin("r2a@example.com", "developer", "read", "r2apass")
		win := w.window(rl, time.Hour)
		if err := w.open(rUser, win); err != nil {
			t.Fatal(err)
		}
		rc, err := w.pgConn(rl.RoleName, "r2apass")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close(ctx)
		mustPG(t, rc, "SET default_transaction_read_only = off", "SET idle_in_transaction_session_timeout = 0", "BEGIN", "ALTER ROLE "+rl.RoleName+" PASSWORD 'x'")
		took, err := w.closeWith(40*time.Second, rUser, win)
		if err != nil || took > 25*time.Second {
			t.Fatalf("close took %v (err %v): the held lock stopped the revocation", took, err)
		}
		if got := w.canLogin(rl.RoleName); got != "f" {
			t.Fatalf("role can log in: %s", got)
		}
		var n int
		if err := rc.QueryRow(ctx, "SELECT 1").Scan(&n); err == nil {
			t.Fatal("the session that held the lock survived")
		}
		if g := w.grantsJSON(); strings.Contains(g, "r2a@example.com") {
			t.Fatalf("grants file still lists the window: %s", g)
		}
	})

	// The app holds a lock on what a write login created.
	t.Run("the app cannot stop a write login's access from ending", func(t *testing.T) {
		wUser, wl := w.newLogin("w2b@example.com", "admin", "write", "w2bpass")
		win := w.window(wl, time.Hour)
		if err := w.open(wUser, win); err != nil {
			t.Fatal(err)
		}
		wc, err := w.pgConn(wl.RoleName, "w2bpass")
		if err != nil {
			t.Fatal(err)
		}
		defer wc.Close(ctx)
		mustPG(t, wc, "SET ROLE NONE", "CREATE TABLE held (id int)", "GRANT SELECT ON held TO app")
		holder, err := w.pgConn("app", w.appPassword())
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Close(ctx)
		mustPG(t, holder, "BEGIN", "SELECT count(*) FROM held")
		took, _ := w.closeWith(40*time.Second, wUser, win) // the REASSIGN part may report that it is not done
		if took > 25*time.Second {
			t.Fatalf("close took %v: the app's lock held up the revocation", took)
		}
		if got := w.canLogin(wl.RoleName); got != "f" {
			t.Fatalf("role can log in: %s", got)
		}
		var n int
		if err := wc.QueryRow(ctx, "SELECT 1").Scan(&n); err == nil {
			t.Fatal("the write session survived")
		}
		// Once the app lets go, the cleanup finishes by itself.
		mustPG(t, holder, "ROLLBACK")
		if err := w.s.pass(ctx, false); err != nil {
			t.Fatalf("the retried cleanup failed: %v", err)
		}
		if got := w.psqlAdminDB("app", "SELECT tableowner FROM pg_tables WHERE tablename='held'"); got != "app" {
			t.Fatalf("table owner %q, want app", got)
		}
	})

	// A write login plants a SECURITY DEFINER function that alters its own
	// role; the app calls it in an open transaction, so an app session holds the
	// role row and is never one of the login's sessions.
	t.Run("an app session holding the role row cannot keep the login enabled", func(t *testing.T) {
		wUser, wl := w.newLogin("wn1@example.com", "admin", "write", "wn1pass")
		win := w.window(wl, time.Hour)
		if err := w.open(wUser, win); err != nil {
			t.Fatal(err)
		}
		wc, err := w.pgConn(wl.RoleName, "wn1pass")
		if err != nil {
			t.Fatal(err)
		}
		defer wc.Close(ctx)
		mustPG(t, wc, "SET ROLE NONE",
			"CREATE FUNCTION public.hold_me() RETURNS void LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN ALTER ROLE "+wl.RoleName+" PASSWORD NULL; END $$",
		)
		holder, err := w.pgConn("app", w.appPassword())
		if err != nil {
			t.Fatal(err)
		}
		defer holder.Close(ctx)
		mustPG(t, holder, "BEGIN", "SELECT public.hold_me()")
		took, err := w.closeWith(40*time.Second, wUser, win)
		if took > 25*time.Second {
			t.Fatalf("close took %v (err %v): the app's lock on the role row held up the revocation", took, err)
		}
		if got := w.canLogin(wl.RoleName); got != "f" {
			t.Fatalf("role can still log in: %s (close: %v)", got, err)
		}
		var n int
		if err := wc.QueryRow(ctx, "SELECT 1").Scan(&n); err == nil {
			t.Fatal("the write session survived")
		}
		// The same holder against the other role changes: a regenerated password
		// and the removal.
		wUser2, wl2 := w.newLogin("wn1b@example.com", "admin", "write", "wn1bpass")
		win2 := w.window(wl2, time.Hour)
		if err := w.open(wUser2, win2); err != nil {
			t.Fatal(err)
		}
		wc2, err := w.pgConn(wl2.RoleName, "wn1bpass")
		if err != nil {
			t.Fatal(err)
		}
		defer wc2.Close(ctx)
		mustPG(t, wc2, "SET ROLE NONE",
			"CREATE FUNCTION public.hold_me2() RETURNS void LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN ALTER ROLE "+wl2.RoleName+" PASSWORD NULL; END $$",
		)
		holder2, err := w.pgConn("app", w.appPassword())
		if err != nil {
			t.Fatal(err)
		}
		defer holder2.Close(ctx)
		mustPG(t, holder2, "BEGIN", "SELECT public.hold_me2()")
		start := time.Now()
		rerr := w.s.HandleRemove(ctx, w.job("db_access_remove", contracts.DbLoginPayload{LoginID: wl2.ID.String()}, wUser2))
		if d := time.Since(start); d > 40*time.Second {
			t.Fatalf("remove took %v (err %v)", d, rerr)
		}
		if got := w.psqlAdmin("SELECT count(*) FROM pg_roles WHERE rolname='" + wl2.RoleName + "'"); got != "0" {
			t.Fatalf("role not dropped while the app held its row: %s (err %v)", got, rerr)
		}
	})

	// Twenty app sessions queue on one advisory lock; each, in its turn, runs
	// the planted function that alters the login's role and then sleeps in its
	// transaction. The waiting ones hold nothing on pg_authid, so one pass of the
	// lock-holder kill misses them and the next takes the row.
	t.Run("sessions queuing for the role row cannot keep the login enabled", func(t *testing.T) {
		wUser, wl := w.newLogin("wp1@example.com", "admin", "write", "wp1pass")
		win := w.window(wl, time.Hour)
		if err := w.open(wUser, win); err != nil {
			t.Fatal(err)
		}
		wc, err := w.pgConn(wl.RoleName, "wp1pass")
		if err != nil {
			t.Fatal(err)
		}
		defer wc.Close(ctx)
		mustPG(t, wc, "SET ROLE NONE",
			"CREATE FUNCTION public.hold_p1() RETURNS void LANGUAGE plpgsql SECURITY DEFINER AS $$ BEGIN ALTER ROLE "+wl.RoleName+" PASSWORD NULL; END $$",
		)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				c, err := w.pgConn("app", w.appPassword())
				if err != nil {
					t.Logf("queued session: connect: %v", err)
					return
				}
				defer c.Close(context.Background())
				for _, q := range []string{"BEGIN", "SELECT pg_advisory_xact_lock(7)", "SELECT public.hold_p1()", "SELECT pg_sleep(30)"} {
					if _, err := c.Exec(context.Background(), q); err != nil {
						t.Logf("queued session: %s: %v", q, err)
						return
					}
				}
				<-stop
			}()
		}
		time.Sleep(2 * time.Second) // the first holds the row, the others queue
		took, cerr := w.closeWith(60*time.Second, wUser, win)
		close(stop)
		t.Logf("close took %v, err %v", took, cerr)
		if got := w.canLogin(wl.RoleName); got != "f" {
			t.Fatalf("role can still log in after %v: %s (close: %v)", took, got, cerr)
		}
		if took > 30*time.Second {
			t.Fatalf("close took %v (err %v)", took, cerr)
		}
		wg.Wait()
	})

	// An orphan sweep that dropped a role without ending its sessions would let
	// a live write session go on inserting as app.
	t.Run("the orphan sweep ends a role's sessions before it drops it", func(t *testing.T) {
		wUser, wl := w.newLogin("wn3@example.com", "admin", "write", "wn3pass")
		win := w.window(wl, time.Hour)
		if err := w.open(wUser, win); err != nil {
			t.Fatal(err)
		}
		wc, err := w.pgConn(wl.RoleName, "wn3pass")
		if err != nil {
			t.Fatal(err)
		}
		defer wc.Close(ctx)
		mustPG(t, wc, "SELECT 1")
		// The login row disappears (an orphan: the role is in the database only).
		if _, err := w.pool.Exec(ctx, `DELETE FROM db_access_windows WHERE login_id=$1`, wl.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := w.pool.Exec(ctx, `DELETE FROM db_logins WHERE id=$1`, wl.ID); err != nil {
			t.Fatal(err)
		}
		if err := w.s.pass(ctx, true); err != nil {
			t.Fatalf("pass: %v", err)
		}
		if got := w.psqlAdmin("SELECT count(*) FROM pg_roles WHERE rolname='" + wl.RoleName + "'"); got != "0" {
			t.Fatalf("orphan role survived the sweep: %s", got)
		}
		var n int
		if err := wc.QueryRow(ctx, "SELECT 1").Scan(&n); err == nil {
			t.Fatal("a live session of the dropped role is still answering")
		}
	})

	// A level change and a regenerated password.
	t.Run("a level change ends the old sessions and the open window", func(t *testing.T) {
		wUser, wl := w.newLogin("w4@example.com", "admin", "write", "w4pass")
		win := w.window(wl, time.Hour)
		if err := w.open(wUser, win); err != nil {
			t.Fatal(err)
		}
		wc, err := w.pgConn(wl.RoleName, "w4pass")
		if err != nil {
			t.Fatal(err)
		}
		defer wc.Close(ctx)
		mustPG(t, wc, "INSERT INTO t VALUES (4, 'before')")
		// The panel switches the login to read and queues set-up.
		if _, err := w.pool.Exec(ctx, `UPDATE db_logins SET access='read', status='pending' WHERE id=$1`, wl.ID); err != nil {
			t.Fatal(err)
		}
		rl, _ := w.q.GetDbLogin(ctx, wl.ID)
		w.setup(wUser, rl)
		var n int
		if err := wc.QueryRow(ctx, "SELECT 1").Scan(&n); err == nil {
			if _, err := wc.Exec(ctx, "INSERT INTO t VALUES (5, 'after the switch to read')"); err == nil {
				t.Fatal("the write session still writes after the login was switched to read")
			}
			t.Fatal("the write session survived the level change")
		}
		if st := w.windowStatus(win); st != "closed" {
			t.Fatalf("window %s, want closed", st)
		}
		if got := w.canLogin(wl.RoleName); got != "f" {
			t.Fatalf("role can log in without a window: %s", got)
		}
		if _, err := w.pgConn(wl.RoleName, "w4pass"); err == nil {
			t.Fatal("a new login worked without a window")
		}
		// A new window gives read access only.
		win2 := w.window(rl, time.Hour)
		if err := w.open(wUser, win2); err != nil {
			t.Fatal(err)
		}
		rc, err := w.pgConn(wl.RoleName, "w4pass")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close(ctx)
		if _, err := rc.Exec(ctx, "INSERT INTO t VALUES (6, 'read login')"); err == nil {
			t.Fatal("the read login wrote")
		}
	})

	t.Run("a regenerated password ends the old sessions and keeps the window", func(t *testing.T) {
		rUser, rl := w.newLogin("r4@example.com", "developer", "read", "r4old")
		win := w.window(rl, time.Hour)
		if err := w.open(rUser, win); err != nil {
			t.Fatal(err)
		}
		oc, err := w.pgConn(rl.RoleName, "r4old")
		if err != nil {
			t.Fatal(err)
		}
		defer oc.Close(ctx)
		w.setVerifier(rl, scramVerifier("r4new"))
		rl, _ = w.q.GetDbLogin(ctx, rl.ID)
		w.setup(rUser, rl)
		var n int
		if err := oc.QueryRow(ctx, "SELECT 1").Scan(&n); err == nil {
			t.Fatal("a session of the old password survived the change")
		}
		if st := w.windowStatus(win); st != "open" {
			t.Fatalf("window %s, want open", st)
		}
		if _, err := w.pgConn(rl.RoleName, "r4old"); err == nil {
			t.Fatal("the old password still works")
		}
		nc, err := w.pgConn(rl.RoleName, "r4new")
		if err != nil {
			t.Fatalf("the new password does not work with the window open: %v", err)
		}
		nc.Close(ctx)
	})

	t.Run("what every database leaves open to PUBLIC is closed", func(t *testing.T) {
		// A database that exists from before: put the defaults back.
		w.psqlAdminDB("postgres", "GRANT CONNECT, TEMPORARY ON DATABASE postgres TO PUBLIC")
		w.psqlAdminDB("postgres", "GRANT CONNECT, TEMPORARY ON DATABASE template1 TO PUBLIC")
		w.psqlAdminDB("app", "GRANT EXECUTE ON FUNCTION lo_create(oid), lo_creat(int4), lo_from_bytea(oid, bytea) TO PUBLIC")
		rUser, rl := w.newLogin("r8@example.com", "developer", "read", "r8pass") // login set-up applies it
		win := w.window(rl, time.Hour)
		if err := w.open(rUser, win); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"postgres", "template1"} {
			if c, err := w.pgConnDB(rl.RoleName, "r8pass", d); err == nil {
				c.Close(ctx)
				t.Errorf("a read login connected to database %s", d)
			}
			if c, err := w.pgConnDB("app", w.appPassword(), d); err == nil {
				c.Close(ctx)
				t.Errorf("the app role connected to database %s", d)
			}
		}
		rc, err := w.pgConn(rl.RoleName, "r8pass")
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close(ctx)
		if _, err := rc.Exec(ctx, "SELECT lo_from_bytea(0, '\\x01'::bytea)"); err == nil {
			t.Error("a read login created a large object")
		}
		if _, err := rc.Exec(ctx, "SELECT lo_create(0)"); err == nil {
			t.Error("a read login created a large object with lo_create")
		}
		if _, err := rc.Exec(ctx, "CREATE TEMP TABLE x (a int)"); err == nil {
			t.Error("a read login created a temporary table")
		}
		// The app keeps what it has.
		mustPG(t, app, "SELECT lo_from_bytea(0, '\\x01'::bytea)", "SELECT lo_create(0)", "CREATE TEMP TABLE x (a int)", "DROP TABLE x")
		// The browser roles still connect and work.
		ro, err := w.pgConn("modulo_ro", w.sealedPassword(w.row.SealedRoPassword))
		if err != nil {
			t.Fatalf("modulo_ro cannot connect: %v", err)
		}
		mustPG(t, ro, "SELECT count(*) FROM t")
		ro.Close(ctx)
		rw, err := w.pgConn("modulo_rw", w.sealedPassword(w.row.SealedRwPassword))
		if err != nil {
			t.Fatalf("modulo_rw cannot connect: %v", err)
		}
		mustPG(t, rw, "INSERT INTO t VALUES (8, 'rw')")
		rw.Close(ctx)
		// The health check does not need CONNECT.
		if out, err := exec.Command("docker", "exec", w.row.ContainerName.String, "pg_isready", "-q", "-h", "127.0.0.1", "-U", "modulo_admin", "-d", "postgres").CombinedOutput(); err != nil {
			t.Errorf("pg_isready: %v %s", err, out)
		}
	})
}

func TestAccessAttacksRedis(t *testing.T) {
	for i, v := range []string{"7", "8"} {
		v, subnet := v, 198+i
		t.Run("redis"+v, func(t *testing.T) { accessAttacksRedis(t, v, subnet) })
	}
}

// A Redis error reply must not read as success.
func accessAttacksRedis(t *testing.T, version string, subnet int) {
	w := newRealWorld(t, "redis", version, subnet)
	ctx := context.Background()
	_, rl := w.newLogin("r6@example.com", "developer", "read", "redispw6")
	script := w.redisClient("app", w.appPassword())
	defer script.Close()
	go func() { // the app runs a script that never ends
		sctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		_ = script.Eval(sctx, "while true do end", nil).Err()
	}()
	probe := w.redisClient("app", w.appPassword())
	defer probe.Close()
	busy := false
	for i := 0; i < 40 && !busy; i++ {
		time.Sleep(500 * time.Millisecond)
		busy = strings.Contains(fmt.Sprint(probe.Ping(ctx).Err()), "BUSY")
	}
	if !busy {
		t.Skip("the server never became busy (the app user cannot run scripts here)")
	}
	t.Cleanup(func() { _ = probe.Do(ctx, "SCRIPT", "KILL").Err() })
	for _, cmd := range []string{"ACL DELUSER " + rl.RoleName, "CLIENT KILL USER " + rl.RoleName, "ACL SETUSER " + rl.RoleName + " off", "PING", "ACL LIST"} {
		if out, err := w.s.Exec(ctx, w.row, cmd+"\n"); err == nil {
			t.Errorf("%q while the server is busy was read as success: %q", cmd, out)
		}
	}
	if err := probe.Do(ctx, "SCRIPT", "KILL").Err(); err != nil {
		t.Fatalf("script kill: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err := w.s.Exec(ctx, w.row, "ACL LIST\n"); err != nil {
		t.Fatalf("after the script ended: %v", err)
	}
}

// Waiting for the lock must not hold a pool connection.
func TestPoolLockerWaitersHoldNoConnection(t *testing.T) {
	_, url := testdb.New(t)
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 8
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	l := poolLocker{pool: pool}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var done atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock, err := l.Lock(ctx, "dbaccess:burst")
			if err != nil {
				return
			}
			defer unlock()
			// The holder needs a connection of its own to do its work.
			if _, err := pool.Exec(ctx, "SELECT pg_sleep(0.05)"); err == nil {
				done.Add(1)
			}
		}()
	}
	// While they queue, unrelated work still gets a connection.
	time.Sleep(500 * time.Millisecond)
	qctx, qcancel := context.WithTimeout(ctx, 5*time.Second)
	if _, err := pool.Exec(qctx, "SELECT 1"); err != nil {
		t.Errorf("an unrelated query could not get a connection while jobs waited: %v", err)
	}
	qcancel()
	wg.Wait()
	if done.Load() != 12 {
		t.Fatalf("%d of 12 callers finished", done.Load())
	}
}
