package backup

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

// DumpDeadline bounds one dump helper (a 20 GiB backup must fit).
const DumpDeadline = 4 * time.Hour

// Exit codes the helper scripts use for the failures worth a name. They never
// carry text: the scripts read the tool's stderr inside the container and only
// search it.
const (
	exitRLS         = 40 // pg_dump refused a table with FORCE ROW LEVEL SECURITY
	exitUnavailable = 41 // the database could not be reached or refused the login
	exitEmpty       = 42 // a Redis database with no keys
	exitLocked      = 43 // a snapshot dump waited 30 s for a table lock (custom format only)
)

// pgScript runs as `sh -c script sh <host> <admin role>`. The password arrives on stdin, never
// in env or argv. pg_dump's stderr goes to the container's memory-backed /tmp (it
// can name tables) and is only searched, never copied out.
//
// The login is `app`, the owner, and never
// --enable-row-security (that silently dumps 0 rows of an RLS table).
// modulo_ro cannot read RLS tables or large objects. --no-owner --no-acl lets the
// dump restore into an empty Postgres under any user; the dump is gzip already.
const pgScript = `IFS= read -r PGPASSWORD || exit 2
export PGPASSWORD PGOPTIONS='-c statement_timeout=0 -c idle_in_transaction_session_timeout=0 -c lock_timeout=0'
pg_dump --format=plain --no-owner --no-acl --compress=gzip:6 -h "$1" -p 5432 -U app -d app 2>/tmp/e
rc=$?
[ "$rc" -eq 0 ] && exit 0
grep -q 'row-level security' /tmp/e && exit 40
grep -qE 'could not translate host|Connection refused|could not connect|connection to server|password authentication failed|the database system is' /tmp/e && exit 41
exit "$rc"`

// pgCustomScript is pgScript for a pg_dump custom-format archive (compressed by
// pg_dump itself, restored with pg_restore): the pre-release snapshots.
// Same login, same stdin password, same fixed exit codes.
const pgCustomScript = `IFS= read -r PGPASSWORD || exit 2
export PGPASSWORD PGOPTIONS='-c statement_timeout=0 -c idle_in_transaction_session_timeout=0 -c lock_timeout=30000'
pg_dump --format=custom --no-owner --no-privileges -h "$1" -p 5432 -U app -d app 2>/tmp/e
rc=$?
[ "$rc" -eq 0 ] && exit 0
grep -q 'lock timeout' /tmp/e && exit 43
grep -q 'row-level security' /tmp/e && exit 40
grep -qE 'could not translate host|Connection refused|could not connect|connection to server|password authentication failed|the database system is' /tmp/e && exit 41
exit "$rc"`

// redisScript is the same idea for Redis: the admin role ($2, <prefix>_admin) is the only
// login that may SYNC. An empty database is not backed up. stdout is the RDB,
// followed by a 40 byte EOF marker the caller drops. Progress goes to stderr,
// which is thrown away.
const redisScript = `IFS= read -r REDISCLI_AUTH || exit 2
export REDISCLI_AUTH
n=$(redis-cli --no-auth-warning -h "$1" --user "$2" DBSIZE 2>/dev/null) || exit 41
case "$n" in ''|*[!0-9]*) exit 41;; esac
[ "$n" -eq 0 ] && exit 42
exec redis-cli --no-auth-warning -h "$1" --user "$2" --rdb - 2>/dev/null`

// RedisEOFMarkerLen is the length of what redis-cli appends to an RDB in stdout
// mode. Redis 8 refuses a file that ends with it.
const RedisEOFMarkerLen = 40

// DumpSpec is what the helper needs to dump one managed database.
type DumpSpec struct {
	Name     string // container name
	Kind     string // "postgres" or "redis"
	Image    string // the database's own image_ref
	User     string // the image's own "uid:gid"
	Network  string // the project network
	Host     string // the database's slug (its network alias)
	Password string // app password (Postgres) or the admin role's password (Redis)
	// RolePrefix is the database's databases.role_prefix ("" = Modulo): Redis dumps log in as <prefix>_admin.
	RolePrefix string
	Deadline   time.Duration
	// Custom makes a Postgres dump a pg_dump custom-format archive instead of
	// gzipped plain SQL (snapshots).
	Custom bool
}

// DumpProducer returns the Producer that runs the helper container and writes
// the dump to the stream. It stops when ctx ends (RunOneShotStream kills and
// removes the container). Errors are fixed codes: dump_failed, rls_forced,
// db_unavailable, empty, timeout; a failed writer error is passed through so
// Stream can tell an upload failure from a dump failure.
func DumpProducer(dk dockerx.Docker, s DumpSpec) (Producer, error) {
	var script string
	switch s.Kind {
	case string(contracts.DatabasePostgres):
		script = pgScript
		if s.Custom {
			script = pgCustomScript
		}
	case string(contracts.DatabaseRedis):
		script = redisScript
	default:
		return nil, fail(contracts.BackupErrInternal)
	}
	spec := dockerx.DumpHelperSpec(s.Name, s.Image, s.User, s.Network, []string{"sh", "-c", script, "sh", s.Host, contracts.DatabaseRole(s.RolePrefix, "admin")})
	if p := dockerx.DumpHelperHardeningProblems(spec); len(p) > 0 {
		return nil, fail(contracts.BackupErrInternal) // never run a helper that is not hardened
	}
	deadline := s.Deadline
	if deadline <= 0 {
		deadline = DumpDeadline
	}
	redis := s.Kind == string(contracts.DatabaseRedis)
	return func(ctx context.Context, w io.Writer) error {
		out := w
		var hb *holdBack
		if redis {
			hb = &holdBack{w: w, n: RedisEOFMarkerLen}
			out = hb
		}
		var written countingWriter
		written.w = out
		exit, err := dk.RunOneShotStream(ctx, spec, strings.NewReader(s.Password+"\n"), &written, deadline)
		switch {
		case err == nil:
		case errors.Is(err, dockerx.ErrOneShotWrite):
			return err
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, dockerx.ErrOneShotDeadline):
			return fail(contracts.BackupErrTimeout)
		case errors.Is(err, dockerx.ErrOneShotNotStarted):
			return fail(contracts.BackupErrDbUnavailable)
		default:
			return fail(contracts.BackupErrInternal)
		}
		switch exit {
		case 0:
		case exitRLS:
			return fail(contracts.BackupErrRlsForced)
		case exitUnavailable:
			return fail(contracts.BackupErrDbUnavailable)
		case exitLocked:
			return fail(contracts.BackupErrDbLocked)
		case exitEmpty:
			return fail(contracts.BackupErrEmpty)
		default:
			return fail(contracts.BackupErrDumpFailed)
		}
		if written.n == 0 || (redis && written.n <= RedisEOFMarkerLen) {
			return fail(contracts.BackupErrDumpFailed) // a clean exit with nothing is not a backup
		}
		return nil
	}, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// holdBack passes everything through except the last n bytes, which stay in its
// buffer and are dropped at the end (redis-cli's EOF marker).
type holdBack struct {
	w   io.Writer
	n   int
	buf []byte
}

func (h *holdBack) Write(p []byte) (int, error) {
	h.buf = append(h.buf, p...)
	if extra := len(h.buf) - h.n; extra > 0 {
		if _, err := h.w.Write(h.buf[:extra]); err != nil {
			return 0, err
		}
		h.buf = append(h.buf[:0], h.buf[extra:]...)
	}
	return len(p), nil
}
