package dbmgr

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deps"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/agent/internal/secrets"
	"github.com/ashis05/modulo/contracts"
)

// ErrNotImplemented marks a function that has no implementation yet.
var ErrNotImplemented = errors.New("dbmgr: not implemented yet")

// adminOutCap bounds what an admin exec returns.
const adminOutCap = 64 << 10

// AdminExec runs script as modulo_admin inside the database's container over the
// in-container unix socket, with the script on stdin (never argv or env; Redis
// passes REDISCLI_AUTH in the exec env). It is the one helper every admin job
// uses, including desktop access.
//
// Postgres: psql with ON_ERROR_STOP and VERBOSITY=sqlstate, so an error line is
// only "ERROR:  <sqlstate>" and never echoes the statement (which can hold a
// password). Redis: redis-cli, one command per line; a line of output that
// starts with "(error)" is an error. On failure the returned error carries the
// exit code and, for Postgres, the sqlstate lines; never the script. out is
// what the script printed and may be returned to a user only by a caller that
// knows the script printed nothing secret.
func AdminExec(ctx context.Context, d deps.Deps, row db.Database, script string) (out string, err error) {
	var sealer Sealer
	if d.Secrets != nil {
		sealer = d.Secrets
	}
	return adminExec(ctx, d.Docker, sealer, row, script)
}

// adminDeadline is the longest any admin exec may run, whatever the caller's
// context says. A caller that wants less passes a context with a shorter one.
const adminDeadline = 90 * time.Second

// pgAdminOptions are the client-side settings every Postgres admin session
// starts with (PGOPTIONS). A client startup option outranks anything stored
// with ALTER DATABASE or ALTER ROLE, which is the point: the app owns database
// app and can store any setting on it, and modulo_admin is a superuser, so a
// stored search_path, role or read-only setting must never reach an admin
// session. They also survive psql's \c. search_path is pg_catalog only (no
// schema the app can write to is ever searched), role=none drops a stored
// SET ROLE, read-only is off (the quota guard may have turned it on), and both
// timeouts are server-side so a statement waiting on a lock ends in the
// backend, not just in the client.
const pgAdminOptions = "-c search_path=pg_catalog -c role=none -c default_transaction_read_only=off" +
	" -c statement_timeout=60000 -c lock_timeout=5000 -c idle_in_transaction_session_timeout=60000" +
	" -c transaction_timeout=0 -c idle_session_timeout=0"

// RoleLockHoldersSQL ends every client session that holds a write lock on the
// catalogs a role change needs: pg_authid (the role row, its password and
// LOGIN), pg_auth_members and pg_db_role_setting. A login the app can reach (a
// write login's SECURITY DEFINER function run by the app) can keep one of
// these in an open transaction forever, and the ALTER ROLE that would disable
// the login waits behind it. Whoever holds the lock is not an agent session:
// sessions of the admin user running this script (session_user: every agent
// session) and the server's own processes are never touched (pg_backend_pid is
// excluded too). Names are schema-qualified. Run it before a role change; while
// the change waits, LockHolderHammer repeats it.
func RoleLockHoldersSQL() string { return roleLockHolders("") }

func roleLockHolders(extra string) string { return roleLockHoldersQuery(extra) + ";\n" }

func roleLockHoldersQuery(extra string) string {
	return `SELECT pg_catalog.count(pg_catalog.pg_terminate_backend(a.pid)) FROM pg_catalog.pg_locks l
 JOIN pg_catalog.pg_stat_activity a ON a.pid = l.pid
 WHERE l.locktype = 'relation' AND l.granted AND l.mode = 'RowExclusiveLock'
 AND l.relation IN ('pg_catalog.pg_authid'::pg_catalog.regclass, 'pg_catalog.pg_auth_members'::pg_catalog.regclass, 'pg_catalog.pg_db_role_setting'::pg_catalog.regclass)
 AND a.backend_type = 'client backend' AND a.usename IS DISTINCT FROM session_user AND a.pid <> pg_catalog.pg_backend_pid()` + extra + "\n"
}

// A single pass kills whoever holds the role row at that moment, and the next
// session waiting behind it (twenty app sessions queue on an advisory lock and
// each alters the role in turn) takes the row before the agent's own ALTER ROLE
// does. So a second admin session repeats the pass while the change waits,
// until the change's session is gone.
const (
	hammerEvery = "0.2"
	hammerGrace = "1.5" // seconds a new hammer session waits for the change's session to appear
	hammerCount = 100   // 100 x 0.2 s: the longest it can run, whatever happens to its exec
)

// HammerTag is a fresh random tag that ties a change to its hammer.
func HammerTag() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func hammerApp(tag string) string { return "modulo-adm-" + tag }

// MarkedScript makes the script's sessions findable: it sets application_name at
// the start and again after every \c (a new connection forgets it).
func MarkedScript(tag, script string) string {
	mark := fmt.Sprintf("SET application_name = '%s';\n", hammerApp(tag))
	var b strings.Builder
	b.WriteString(mark)
	for _, line := range strings.SplitAfter(script, "\n") {
		b.WriteString(line)
		if strings.HasPrefix(line, `\c `) {
			b.WriteString(mark)
		}
	}
	return b.String()
}

// LockHolderHammerScript is the second session's script: the lock-holder pass
// every 0.2 s, but only while a session marked with tag exists, so it does
// nothing once the change it serves is over, even if its exec outlives it.
func LockHolderHammerScript(tag string) string {
	// application_name can be set and read by any session, so the marker only
	// counts on a session of the admin user (m.usename = session_user).
	marked := fmt.Sprintf("EXISTS (SELECT FROM pg_catalog.pg_stat_activity m WHERE m.application_name = '%s' AND m.usename = session_user AND m.pid <> pg_catalog.pg_backend_pid())", hammerApp(tag))
	// The pass returns a row only while the change's session exists (or this
	// session is younger than hammerGrace, so the change can connect first);
	// \watch m=1 stops on the first pass that returns none, and psql exits.
	grace := fmt.Sprintf("(SELECT s.backend_start FROM pg_catalog.pg_stat_activity s WHERE s.pid = pg_catalog.pg_backend_pid()) > pg_catalog.now() - interval '%s seconds'", hammerGrace)
	return fmt.Sprintf("SELECT t.n FROM (%s) t(n) WHERE %s OR %s;\n\\watch i=%s c=%d m=1\n",
		strings.TrimSpace(roleLockHoldersQuery(" AND "+marked)), marked, grace, hammerEvery, hammerCount)
}

// WithLockHolderHammer runs the script as one exec while a second exec repeats
// the lock-holder pass, and always ends the second one before it returns: its
// context is cancelled (which closes its stream) and it is waited for. The
// hammer's own result is ignored; its count bounds it even if the container
// keeps the process.
func WithLockHolderHammer(ctx context.Context, exec func(ctx context.Context, script string) (string, error), script string) (string, error) {
	tag := HammerTag()
	hctx, cancel := context.WithTimeout(ctx, adminDeadline)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = exec(hctx, LockHolderHammerScript(tag))
	}()
	out, err := exec(ctx, MarkedScript(tag, script))
	cancel()
	<-done
	return out, err
}

// roleOf is the name of one of the platform roles inside the database: its own
// family (databases.role_prefix, "modulo" unless configured otherwise) plus the
// purpose, "admin", "ro", "rw" or (Redis) "health".
func roleOf(row db.Database, purpose string) string {
	return contracts.DatabaseRole(row.RolePrefix, purpose)
}

// pgExecAs is psql as the given superuser over the in-container socket, the
// script on stdin, with the admin session options. adminExec uses it with the
// database's admin role; database_rename with a temporary superuser.
func pgExecAs(ctx context.Context, dk dockerx.Docker, container, user, script string) (string, error) {
	code, out, err := dk.Exec(ctx, container,
		[]string{"psql", "-X", "-q", "-v", "ON_ERROR_STOP=1", "-v", "VERBOSITY=sqlstate",
			"-h", "/var/run/postgresql", "-U", user, "-d", "postgres"},
		strings.NewReader(script), []string{"PGOPTIONS=" + pgAdminOptions}, adminOutCap)
	if err != nil {
		return "", fmt.Errorf("exec in database container: %w", err)
	}
	if code != 0 {
		return "", fmt.Errorf("postgres admin script failed (exit %d): %s", code, sqlstateOnly(out))
	}
	return out, nil
}

func adminExec(ctx context.Context, dk dockerx.Docker, sealer Sealer, row db.Database, script string) (string, error) {
	if dk == nil {
		return "", errors.New("the agent has no Docker client configured")
	}
	ctx, cancel := context.WithTimeout(ctx, adminDeadline)
	defer cancel()
	name := row.ContainerName.String
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		return pgExecAs(ctx, dk, name, roleOf(row, "admin"), script)
	case contracts.DatabaseRedis:
		if sealer == nil {
			return "", errors.New("no sealer to open the redis admin password")
		}
		pw, err := sealer.OpenSealed(row.SealedAdminPassword, row.KeyID.String)
		if err != nil {
			return "", fmt.Errorf("open redis admin password: %w", err)
		}
		code, out, err := dk.Exec(ctx, name,
			[]string{"redis-cli", "--no-auth-warning", "--user", roleOf(row, "admin")},
			strings.NewReader(script), []string{"REDISCLI_AUTH=" + pw.Value()}, adminOutCap)
		if err != nil {
			return "", fmt.Errorf("exec in database container: %w", err)
		}
		if code != 0 {
			return "", fmt.Errorf("redis admin script failed (exit %d)", code)
		}
		if err := checkRedisReplies(script, out, roleOf(row, "admin")); err != nil {
			return "", err
		}
		return out, nil
	}
	return "", fmt.Errorf("unknown database kind %q", row.Kind)
}

var (
	redisIntRe  = regexp.MustCompile(`^(\(integer\) )?-?\d+$`)
	redisUserRe = regexp.MustCompile(`^user \S+ (on|off) `)
)

// checkRedisReplies reads what redis-cli printed for a script and returns an
// error unless every command got the reply it should: OK for ACL SETUSER, an
// integer for ACL DELUSER and CLIENT KILL, PONG for PING, and for ACL LIST a
// list of "user ..." lines that at least holds the permanent users. Anything
// else (BUSY, LOADING, NOPERM, MISCONF, an error, a missing reply, an extra
// line) is a failure. Errors never carry the script or the output.
func checkRedisReplies(script, out, admin string) error {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	bad := errors.New("redis admin script failed: an unexpected reply")
	i := 0
	for _, cmd := range strings.Split(script, "\n") {
		f := strings.Fields(cmd)
		if len(f) == 0 {
			continue
		}
		verb := strings.ToUpper(f[0])
		if verb == "ACL" && len(f) > 1 {
			verb += " " + strings.ToUpper(f[1])
		}
		if verb == "CLIENT" && len(f) > 1 {
			verb += " " + strings.ToUpper(f[1])
		}
		if verb == "ACL LIST" {
			var names []string
			for i < len(lines) && redisUserRe.MatchString(lines[i]) {
				names = append(names, strings.Fields(lines[i])[1])
				i++
			}
			have := map[string]bool{}
			for _, n := range names {
				have[n] = true
			}
			if !have["default"] || !have["app"] || !have[admin] {
				return bad
			}
			continue
		}
		if i >= len(lines) {
			return bad
		}
		l := lines[i]
		i++
		switch verb {
		case "ACL SETUSER":
			if l != "OK" {
				return bad
			}
		case "ACL DELUSER", "CLIENT KILL", "DBSIZE":
			if !redisIntRe.MatchString(l) {
				return bad
			}
		case "PING":
			if l != "PONG" {
				return bad
			}
		default:
			return bad
		}
	}
	if i != len(lines) {
		return bad
	}
	return nil
}

// sqlstateOnly keeps only "ERROR:  <5 chars>" lines, whatever psql printed.
func sqlstateOnly(out string) string {
	var keep []string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "ERROR:") && len(strings.TrimSpace(strings.TrimPrefix(l, "ERROR:"))) == 5 {
			keep = append(keep, l)
		}
	}
	if len(keep) == 0 {
		return "no sqlstate"
	}
	return strings.Join(keep, "; ")
}

// dbPasswords are the opened passwords of one database, in memory only.
type dbPasswords struct {
	App, Ro, Rw, Admin secrets.Secret
}

func openPasswords(sealer Sealer, row db.Database) (dbPasswords, error) {
	key := row.KeyID.String
	open := func(b []byte) (secrets.Secret, error) { return sealer.OpenSealed(b, key) }
	var p dbPasswords
	var err error
	if p.App, err = open(row.SealedPassword); err != nil {
		return p, fmt.Errorf("open app password: %w", err)
	}
	if p.Ro, err = open(row.SealedRoPassword); err != nil {
		return p, fmt.Errorf("open read-only password: %w", err)
	}
	if p.Rw, err = open(row.SealedRwPassword); err != nil {
		return p, fmt.Errorf("open read-write password: %w", err)
	}
	if row.Kind == string(contracts.DatabaseRedis) {
		if p.Admin, err = open(row.SealedAdminPassword); err != nil {
			return p, fmt.Errorf("open admin password: %w", err)
		}
	}
	return p, nil
}

func (p dbPasswords) redisCreds() Creds {
	return Creds{AdminHash: sha256Hex(p.Admin.Value()), AppHash: sha256Hex(p.App.Value()),
		RoHash: sha256Hex(p.Ro.Value()), RwHash: sha256Hex(p.Rw.Value())}
}

// PostgresHardenScript closes what every Postgres database leaves open by
// default and the desktop logins would otherwise use: any role may
// connect to the postgres and template1 databases, create temporary tables
// there, and create large objects, which makes a role undroppable and lets a
// reader fill the disk. It revokes those from PUBLIC and gives the app role
// what it has today. Idempotent, it only revokes and grants, and it names every
// object with its schema (a superuser runs it in database app). It runs in the
// init script and again on every desktop login set-up, so databases that exist
// already get it too. It ends connected to database postgres.
func PostgresHardenScript() string {
	const fns = "pg_catalog.lo_create(pg_catalog.oid), pg_catalog.lo_creat(pg_catalog.int4), pg_catalog.lo_from_bytea(pg_catalog.oid, pg_catalog.bytea)"
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	w(`\set owner app`)
	w("REVOKE CONNECT, TEMPORARY ON DATABASE postgres FROM PUBLIC;")
	w("REVOKE CONNECT, TEMPORARY ON DATABASE template1 FROM PUBLIC;")
	w("REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC;", fns)
	// A database owner may switch connections off for everyone, even superusers.
	w("ALTER DATABASE app WITH ALLOW_CONNECTIONS true;")
	w("GRANT TEMPORARY ON DATABASE app TO :owner;")
	for _, d := range []string{"app", "template1"} {
		w(`\c %s`, d)
		w("REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC;", fns)
		if d == "app" {
			w("GRANT EXECUTE ON FUNCTION %s TO :owner;", fns)
		}
	}
	w(`\c postgres`)
	return b.String()
}

// PostgresInitScript is the one idempotent init script. The passwords are hex,
// so quoting them is safe. It creates and alters only: it never drops, deletes
// or truncates anything, so running it against a database that holds data
// (a retried create) is safe. Every catalog name carries its schema.
func PostgresInitScript(app, ro, rw string) string {
	return PostgresInitScriptFor(contracts.DefaultRolePrefix, app, ro, rw)
}

// PostgresInitScriptFor is PostgresInitScript for a database whose roles are
// <prefix>_admin, <prefix>_ro and <prefix>_rw (databases.role_prefix).
func PostgresInitScriptFor(prefix, app, ro, rw string) string {
	roRole, rwRole, adminRole := contracts.DatabaseRole(prefix, "ro"), contracts.DatabaseRole(prefix, "rw"), contracts.DatabaseRole(prefix, "admin")
	const attrs = "LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS"
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	// Roles: create when missing, then always set the attributes and password.
	for _, r := range []struct{ name, extra, pw string }{
		{"app", "", app},
		{roRole, " CONNECTION LIMIT 5", ro},
		{rwRole, " CONNECTION LIMIT 3", rw},
	} {
		w("DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%s') THEN CREATE ROLE %s; END IF; END $$;", r.name, r.name)
		w("ALTER ROLE %s WITH %s%s PASSWORD '%s';", r.name, attrs, r.extra, r.pw)
	}
	// CREATE DATABASE cannot run in a transaction or a DO block.
	w(`SELECT 'CREATE DATABASE app OWNER app' WHERE NOT EXISTS (SELECT FROM pg_catalog.pg_database WHERE datname = 'app') \gexec`)
	w("ALTER DATABASE app OWNER TO app;")
	w("REVOKE ALL ON DATABASE app FROM PUBLIC;")
	// The browser's read-only role: privilege is the real barrier.
	w("GRANT pg_read_all_data TO %s;", roRole)
	w("GRANT CONNECT ON DATABASE app TO %s;", roRole)
	w("ALTER ROLE %s SET default_transaction_read_only = on;", roRole)
	w("ALTER ROLE %s SET statement_timeout = '15s';", roRole)
	w("ALTER ROLE %s SET lock_timeout = '2s';", roRole)
	w("ALTER ROLE %s SET idle_in_transaction_session_timeout = '10s';", roRole)
	w("ALTER ROLE %s SET client_connection_check_interval = '2s';", roRole)
	// The browser's write role: a member of app, sessions start as app.
	w("GRANT app TO %s WITH INHERIT TRUE, SET TRUE;", rwRole)
	w("ALTER ROLE %s SET role = 'app';", rwRole)
	w("ALTER ROLE %s SET statement_timeout = '60s';", rwRole)
	w("ALTER ROLE %s SET client_connection_check_interval = '2s';", rwRole)
	w(`\c app`)
	w("REVOKE CREATE ON SCHEMA public FROM PUBLIC;")
	w(`\c postgres`)
	b.WriteString(PostgresHardenScript())
	// Socket only from now on. The entrypoint set a throwaway password.
	w("ALTER ROLE %s PASSWORD NULL;", adminRole)
	return b.String()
}

// initDatabase runs after the container is healthy. Postgres: the script above.
// Redis: nothing to create (the ACL file holds the permanent users), so it only
// checks that modulo_admin and app can log in.
func (s *Service) initDatabase(ctx context.Context, row db.Database, p dbPasswords) error {
	switch contracts.DatabaseKind(row.Kind) {
	case contracts.DatabasePostgres:
		_, err := adminExec(ctx, s.Docker, s.Sealer, row, PostgresInitScriptFor(row.RolePrefix, p.App.Value(), p.Ro.Value(), p.Rw.Value()))
		return err
	case contracts.DatabaseRedis:
		if _, err := adminExec(ctx, s.Docker, s.Sealer, row, "PING\n"); err != nil {
			return fmt.Errorf("redis admin login: %w", err)
		}
		code, out, err := s.Docker.Exec(ctx, row.ContainerName.String,
			[]string{"redis-cli", "--no-auth-warning", "--user", "app", "PING"}, nil,
			[]string{"REDISCLI_AUTH=" + p.App.Value()}, 1024)
		if err != nil {
			return fmt.Errorf("redis app login: %w", err)
		}
		if code != 0 || !strings.Contains(out, "PONG") {
			return errors.New("redis app login failed")
		}
	}
	return nil
}
