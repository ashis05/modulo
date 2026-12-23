package dbaccess

import (
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/dbmgr"
)

// Everything here builds a script for dbmgr.AdminExec (stdin of psql or
// redis-cli). Every value that goes into a script is validated first: a role
// name must match roleRe exactly, a verifier must pass ParseVerifier, a Redis
// hash must be 64 lowercase hex. Nothing the browser sent is ever pasted
// without that check, so a script cannot be injected into.

// roleRe is the one shape of a desktop login role: ix_ and 12 lowercase hex.
// The orphan sweep matches with it (strictly, in Go and in SQL), so the
// platform roles app, modulo_ro, modulo_rw and modulo_admin can never be touched.
var roleRe = regexp.MustCompile(`^ix_[0-9a-f]{12}$`)

// roleSQLPattern is roleRe for Postgres (the same strict match, in the query).
const roleSQLPattern = `^ix_[0-9a-f]{12}$`

var (
	scramRe     = regexp.MustCompile(`^SCRAM-SHA-256\$(\d+):([A-Za-z0-9+/=]+)\$([A-Za-z0-9+/=]+):([A-Za-z0-9+/=]+)$`)
	redisHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ValidRole reports whether name is an ix_ login role name.
func ValidRole(name string) bool { return roleRe.MatchString(name) }

// ErrBadVerifier is returned for a verifier that is not acceptable. Its text
// never contains the verifier.
var ErrBadVerifier = errors.New("the verifier is not a valid SCRAM-SHA-256 verifier")

// ParseVerifier validates a Postgres SCRAM-SHA-256 verifier: iterations 4096 to
// 200000, a 16-byte salt, a 32-byte StoredKey and a 32-byte ServerKey. Anything
// else (an MD5 hash, a plain password) is refused.
func ParseVerifier(v string) error {
	m := scramRe.FindStringSubmatch(v)
	if m == nil {
		return ErrBadVerifier
	}
	iter, err := strconv.Atoi(m[1])
	if err != nil || iter < 4096 || iter > 200000 {
		return ErrBadVerifier
	}
	for i, want := range []int{16, 32, 32} {
		b, err := base64.StdEncoding.DecodeString(m[2+i])
		if err != nil || len(b) != want {
			return ErrBadVerifier
		}
	}
	return nil
}

// ErrBadHash is returned for a Redis password hash that is not 64 hex digits.
var ErrBadHash = errors.New("the password hash is not 64 lowercase hex digits")

// ParseRedisHash validates the SHA-256 the browser sends for a Redis login.
func ParseRedisHash(h string) error {
	if !redisHashRe.MatchString(h) {
		return ErrBadHash
	}
	return nil
}

// pgTime is the timestamp form used in VALID UNTIL: UTC, whole seconds, rounded
// DOWN so the role never outlives the window.
func pgTime(t time.Time) string { return t.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z") }

// PostgresLoginScript creates or updates the login role, DISABLED (NOLOGIN on
// create; an existing role keeps its LOGIN flag, so regenerating a password
// while a window is open does not close it). write adds the app membership;
// read adds pg_read_all_data. Idempotent. Every catalog name carries its schema.
func PostgresLoginScript(role, verifier string, write bool) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	if err := ParseVerifier(verifier); err != nil {
		return "", err
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	b.WriteString(dbmgr.RoleLockHoldersSQL()) // the role row may be held by an app session
	w("DO $$ BEGIN IF NOT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%s') THEN CREATE ROLE %s NOLOGIN; END IF; END $$;", role, role)
	w("ALTER ROLE %s NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS CONNECTION LIMIT 5 PASSWORD '%s';", role, verifier)
	w("ALTER ROLE %s SET statement_timeout = '60s';", role)
	w("ALTER ROLE %s SET idle_in_transaction_session_timeout = '5min';", role)
	w("ALTER ROLE %s SET idle_session_timeout = '30min';", role)
	w("GRANT CONNECT ON DATABASE app TO %s;", role)
	if write {
		w("REVOKE pg_read_all_data FROM %s;", role)
		w("GRANT app TO %s WITH INHERIT TRUE, SET TRUE;", role)
		w("ALTER ROLE %s SET role = 'app';", role)
		w("ALTER ROLE %s RESET default_transaction_read_only;", role)
	} else {
		w("REVOKE app FROM %s;", role)
		w("GRANT pg_read_all_data TO %s;", role)
		w("ALTER ROLE %s RESET role;", role)
		w("ALTER ROLE %s SET default_transaction_read_only = on;", role)
	}
	return b.String(), nil
}

// postgresEnableScript lets the role log in until the window ends.
func postgresEnableScript(role string, until time.Time) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	return fmt.Sprintf("ALTER ROLE %s LOGIN VALID UNTIL '%s';\n", role, pgTime(until)), nil
}

// terminateSQL ends every session of a login role.
func terminateSQL(role string) string {
	return fmt.Sprintf("SELECT pg_catalog.count(pg_catalog.pg_terminate_backend(pid)) FROM pg_catalog.pg_stat_activity WHERE usename = '%s' AND pid <> pg_catalog.pg_backend_pid();\n", role)
}

// postgresEndAccessScript ends a login's access in the order that leaves no gap:
// end its sessions first (that also ends a transaction that holds a lock the
// next statement would wait for), stop new logins, and end the sessions again
// (one that was past authentication when the role was disabled). It touches no
// object the role or the app owns, so nothing the app can do blocks it. The
// caller repeats it until no session remains.
func postgresEndAccessScript(role string) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	var b strings.Builder
	b.WriteString(dbmgr.RoleLockHoldersSQL())
	b.WriteString(terminateSQL(role))
	fmt.Fprintf(&b, "SELECT 'ALTER ROLE %s NOLOGIN' WHERE EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%s') \\gexec\n", role, role)
	b.WriteString(terminateSQL(role))
	return b.String(), nil
}

// postgresEndSessionsScript ends a login's sessions and changes nothing else.
func postgresEndSessionsScript(role string) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	return terminateSQL(role), nil
}

// ownedGuardLines starts a block that runs only when the role exists. The
// existence check runs in database postgres (roles are cluster-wide), so no
// name-resolving query ever runs as the superuser inside database app, whose
// settings and objects the app controls.
func ownedGuardLines(role string) string {
	return fmt.Sprintf("SELECT EXISTS (SELECT FROM pg_catalog.pg_roles WHERE rolname = '%s') AS role_exists \\gset\n\\if :role_exists\n", role)
}

// postgresReassignScript hands what a write login created to app, so nothing
// the window made is left unusable by the app. A retryable cleanup: it needs
// locks the app can hold, so it runs with a lock timeout and failing is not an
// error for the access itself. The statement inside database app is a bare
// REASSIGN.
func postgresReassignScript(role string) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	var b strings.Builder
	b.WriteString("\\set owner app\n")
	b.WriteString("ALTER DATABASE app WITH ALLOW_CONNECTIONS true;\n")
	b.WriteString(ownedGuardLines(role))
	b.WriteString("\\c app\n")
	fmt.Fprintf(&b, "REASSIGN OWNED BY %s TO :owner;\n", role)
	b.WriteString("\\c postgres\n")
	b.WriteString("\\endif\n")
	return b.String(), nil
}

// postgresSessionsScript prints how many sessions the role still has.
func postgresSessionsScript(role string) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	return fmt.Sprintf("\\t on\n\\a\nSELECT pg_catalog.count(*) FROM pg_catalog.pg_stat_activity WHERE usename = '%s';\n", role), nil
}

// postgresDropScript removes the role and everything it owns, in database app
// and in postgres. Safe when the role is already gone. Run it only after the
// access has ended (postgresEndAccessScript): it is cleanup, and it can wait
// for locks the app holds.
func postgresDropScript(role string) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	var b strings.Builder
	b.WriteString("\\set owner app\n")
	b.WriteString("ALTER DATABASE app WITH ALLOW_CONNECTIONS true;\n")
	b.WriteString(ownedGuardLines(role))
	b.WriteString("\\c app\n")
	fmt.Fprintf(&b, "REASSIGN OWNED BY %s TO :owner;\n", role)
	fmt.Fprintf(&b, "DROP OWNED BY %s;\n", role)
	b.WriteString("\\c postgres\n")
	b.WriteString(dbmgr.RoleLockHoldersSQL())
	fmt.Fprintf(&b, "DROP OWNED BY %s;\n", role)
	fmt.Fprintf(&b, "DROP ROLE %s;\n", role)
	b.WriteString("\\endif\n")
	return b.String(), nil
}

// postgresListScript prints one line per ix_* role:
// name|canlogin|valid until|sessions|member of app|objects it owns.
// The match is strict, so no platform role can ever be listed. The owned count
// comes from the shared catalog pg_shdepend, so it is read from database
// postgres without ever connecting to app.
func postgresListScript() string {
	return `\t on
\a
SELECT r.rolname, r.rolcanlogin, coalesce(pg_catalog.to_char(r.rolvaliduntil AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''),
       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_stat_activity a WHERE a.usename = r.rolname),
       EXISTS (SELECT FROM pg_catalog.pg_auth_members m JOIN pg_catalog.pg_roles g ON g.oid = m.roleid WHERE m.member = r.oid AND g.rolname = 'app'),
       (SELECT pg_catalog.count(*) FROM pg_catalog.pg_shdepend d WHERE d.refclassid = 'pg_catalog.pg_authid'::pg_catalog.regclass
          AND d.refobjid = r.oid AND d.deptype = 'o')
FROM pg_catalog.pg_roles r WHERE r.rolname ~ '` + roleSQLPattern + `' ORDER BY r.rolname;
`
}

// pgRole is one row of postgresListScript.
type pgRole struct {
	Name       string
	CanLogin   bool
	ValidUntil string // "" when none
	Sessions   int
	// Writer is whether the role is a member of app; WriterKnown is false for a
	// short row (older output), so a level change is never guessed.
	Writer      bool
	WriterKnown bool
	Owns        int
}

func parsePostgresRoles(out string) ([]pgRole, error) {
	var roles []pgRole
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		f := strings.Split(l, "|")
		if len(f) != 4 && len(f) != 6 {
			continue // psql noise (a warning line)
		}
		if !ValidRole(f[0]) {
			continue // never act on a name outside the strict pattern
		}
		n, err := strconv.Atoi(f[3])
		if err != nil {
			return nil, errors.New("unexpected role list from the database")
		}
		r := pgRole{Name: f[0], CanLogin: f[1] == "t", ValidUntil: f[2], Sessions: n}
		if len(f) == 6 {
			owns, err := strconv.Atoi(f[5])
			if err != nil {
				return nil, errors.New("unexpected role list from the database")
			}
			r.Writer, r.WriterKnown, r.Owns = f[4] == "t", true, owns
		}
		roles = append(roles, r)
	}
	return roles, nil
}

// ---- Redis

// redisACLRules is the rule string of a Redis login. `reset` first, so an
// existing user never keeps a rule from an earlier access level. Dangerous and
// admin commands are removed AFTER the allowed categories (later rules win),
// then the harmless ones desktop tools need are added back.
func redisACLRules(hash string, write, on bool) (string, error) {
	if err := ParseRedisHash(hash); err != nil {
		return "", err
	}
	state := "off"
	if on {
		state = "on"
	}
	rules := []string{"reset", state, "#" + hash, "~*", "resetchannels", "+@read", "+@connection", "+@transaction"}
	if write {
		rules = append(rules, "+@write")
	}
	rules = append(rules, "-@dangerous", "-@admin", "+info", "+scan", "+type", "+ttl", "+dbsize")
	return strings.Join(rules, " "), nil
}

func redisSetUser(role, hash string, write, on bool) (string, error) {
	if !ValidRole(role) {
		return "", fmt.Errorf("bad role name")
	}
	r, err := redisACLRules(hash, write, on)
	if err != nil {
		return "", err
	}
	return "ACL SETUSER " + role + " " + r + "\n", nil
}

// redisUser is one entry of ACL LIST.
type redisUser struct {
	Write bool // the rules include +@write
	Name  string
	On    bool
}

// parseACLList reads `ACL LIST` output. It keeps only ix_ names that match the
// strict pattern, so the permanent users (default, app, modulo_*) are invisible
// to everything that follows.
func parseACLList(out string) []redisUser {
	var users []redisUser
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(l))
		if len(f) < 3 || f[0] != "user" || !ValidRole(f[1]) {
			continue
		}
		u := redisUser{Name: f[1], On: f[2] == "on"}
		for _, r := range f[3:] {
			u.Write = u.Write || r == "+@write"
		}
		users = append(users, u)
	}
	return users
}
