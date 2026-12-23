package dbmgr

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

// Every Redis admin command must get the reply it should; anything
// else (BUSY, LOADING, NOPERM, a missing reply, an extra line) is an error.
func TestRedisRepliesAreChecked(t *testing.T) {
	const list = "user default on nopass ~* +@all\nuser app on #aa ~* +@all\nuser modulo_admin on #bb ~* +@all\nuser ix_0123456789ab off #cc ~*\n"
	for _, c := range []struct {
		name, script, out string
		ok                bool
	}{
		{"setuser ok", "ACL SETUSER x on\n", "OK\n", true},
		{"setuser busy", "ACL SETUSER x on\n", "BUSY Redis is busy running a script. You can only call SCRIPT KILL or SHUTDOWN NOSAVE.\n", false},
		{"deluser count", "ACL DELUSER x\n", "1\n", true},
		{"deluser tty count", "ACL DELUSER x\n", "(integer) 0\n", true},
		{"deluser busy", "ACL DELUSER x\n", "BUSY Redis is busy running a script.\n", false},
		{"deluser loading", "ACL DELUSER x\n", "LOADING Redis is loading the dataset in memory\n", false},
		{"kill noperm", "CLIENT KILL USER x\n", "NOPERM this user has no permissions to run the 'client' command\n", false},
		{"kill count", "CLIENT KILL USER x\n", "0\n", true},
		{"error", "ACL SETUSER x on\n", "(error) ERR bad\n", false},
		{"no reply", "ACL DELUSER x\n", "", false},
		{"extra line", "ACL DELUSER x\n", "1\nOK\n", false},
		{"ping", "PING\n", "PONG\n", true},
		{"ping busy", "PING\n", "BUSY Redis is busy\n", false},
		{"list", "ACL LIST\n", list, true},
		{"list busy", "ACL LIST\n", "BUSY Redis is busy\n", false},
		{"list without the permanent users", "ACL LIST\n", "user ix_0123456789ab off #cc ~*\n", false},
		{"two commands", "ACL SETUSER x on\nACL DELUSER y\n", "OK\n0\n", true},
		{"second one fails", "ACL SETUSER x on\nACL DELUSER y\n", "OK\nMISCONF Redis is configured to save RDB snapshots\n", false},
		{"unknown command", "FLUSHALL\n", "OK\n", false},
	} {
		err := checkRedisReplies(c.script, c.out, "modulo_admin")
		if (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
		if err != nil && (strings.Contains(err.Error(), "BUSY") || strings.Contains(err.Error(), "ix_")) {
			t.Errorf("%s: the error carries the output: %v", c.name, err)
		}
	}
}

func TestAdminExecRedisRefusesABusyReply(t *testing.T) {
	f := newFixture(t, "redis", "8")
	_ = f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	f.dk.ExecFunc = func(dockerx.FakeExec) (int, string, error) {
		return 0, "BUSY Redis is busy running a script. You can only call SCRIPT KILL or SHUTDOWN NOSAVE.\n", nil
	}
	if _, err := adminExec(context.Background(), f.dk, f.seals, f.st.snapshot(), "ACL DELUSER ix_0123456789ab\n"); err == nil {
		t.Fatal("a BUSY reply was read as success")
	}
}

// Every Postgres admin session starts with client options that no
// ALTER DATABASE or ALTER ROLE setting can override, and has a deadline.
func TestAdminExecPostgresSendsHardenedClientOptions(t *testing.T) {
	f := newFixture(t, "postgres", "18")
	_ = f.svc.HandleCreate(context.Background(), f.job(contracts.JobDatabaseCreate))
	var env []string
	f.dk.ExecFunc = func(c dockerx.FakeExec) (int, string, error) { env = c.Env; return 0, "", nil }
	if _, err := adminExec(context.Background(), f.dk, f.seals, f.st.snapshot(), "SELECT 1;\n"); err != nil {
		t.Fatal(err)
	}
	var opts string
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "PGOPTIONS="); ok {
			opts = v
		}
	}
	for _, want := range []string{"search_path=pg_catalog", "role=none", "default_transaction_read_only=off", "statement_timeout=", "lock_timeout=", "transaction_timeout=0", "idle_session_timeout=0"} {
		if !strings.Contains(opts, want) {
			t.Errorf("PGOPTIONS %q lacks %s", opts, want)
		}
	}
}

// The init script revokes what every database leaves open to PUBLIC,
// and the harden script is also what desktop set-up re-applies.
func TestInitScriptHardens(t *testing.T) {
	s := PostgresInitScript("a", "b", "c")
	h := PostgresHardenScript()
	if !strings.Contains(s, h) {
		t.Error("the init script does not include the harden script")
	}
	for _, want := range []string{
		"REVOKE CONNECT, TEMPORARY ON DATABASE postgres FROM PUBLIC",
		"REVOKE CONNECT, TEMPORARY ON DATABASE template1 FROM PUBLIC",
		"REVOKE EXECUTE ON FUNCTION pg_catalog.lo_create(pg_catalog.oid)",
		"GRANT EXECUTE ON FUNCTION pg_catalog.lo_create(pg_catalog.oid)",
		"TO :owner;", `\set owner app`,
	} {
		if !strings.Contains(h, want) {
			t.Errorf("harden script lacks %q", want)
		}
	}
	for _, bad := range []string{" pg_roles", " pg_database"} {
		if strings.Contains(s, bad) {
			t.Errorf("init script uses %q without a schema", bad)
		}
	}
}

// The second session always ends with the change it serves, and the script
// carries the marker the hammer looks for, again after every \c.
func TestLockHolderHammerAlwaysEnds(t *testing.T) {
	var mu sync.Mutex
	var scripts []string
	hammerEnded := make(chan struct{})
	exec := func(ctx context.Context, script string) (string, error) {
		mu.Lock()
		scripts = append(scripts, script)
		mu.Unlock()
		if strings.Contains(script, `\watch`) {
			<-ctx.Done() // a hammer that only stops when it is told to
			close(hammerEnded)
			return "", ctx.Err()
		}
		return "main done", nil
	}
	out, err := WithLockHolderHammer(context.Background(), exec, "ALTER ROLE ix_000000000000 NOLOGIN;\n\\c app\nSELECT 1;\n\\c postgres\n")
	if err != nil || out != "main done" {
		t.Fatalf("%q %v", out, err)
	}
	select {
	case <-hammerEnded:
	default:
		t.Fatal("WithLockHolderHammer returned while the second exec was still running")
	}
	mu.Lock()
	defer mu.Unlock()
	var main, hammer string
	for _, s := range scripts {
		if strings.Contains(s, `\watch`) {
			hammer = s
		} else {
			main = s
		}
	}
	if n := strings.Count(main, "SET application_name = 'modulo-adm-"); n != 3 {
		t.Errorf("the marker is set %d times, want 3 (start and after each \\c): %s", n, main)
	}
	for _, want := range []string{"pg_terminate_backend", "application_name = 'modulo-adm-", `\watch i=0.2 c=100`, "session_user"} {
		if !strings.Contains(hammer, want) {
			t.Errorf("hammer script lacks %q: %s", want, hammer)
		}
	}
	if strings.Contains(hammer, "modulo_admin") {
		t.Error("the hammer names a platform role")
	}
}
