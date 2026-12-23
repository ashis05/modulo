package dbmgr

import (
	"fmt"
	"strings"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/deploy"
	"github.com/ashis05/modulo/agent/internal/dockerx"
	"github.com/ashis05/modulo/contracts"
)

// AppHashFile is where password rotation keeps the app user's current ACL hash
// on the data volume. The start command applies it over the hash in REDIS_ACL,
// so a restart or a recreate of the container never brings an old password
// back, and rotating needs no recreate (open connections survive).
const AppHashFile = "/data/modulo-app.hash"

// Creds is what BuildSpec needs beyond the row. Everything here is in memory
// only. The container environment gets Postgres's throwaway password (never
// used again) or Redis's SHA-256 hashes, never a plaintext password.
type Creds struct {
	// PGThrowaway is POSTGRES_PASSWORD, needed only so the image's entrypoint
	// runs initdb. Init sets the admin role's password to NULL right after.
	PGThrowaway string
	// Redis password hashes (sha256Hex of each password).
	AdminHash, AppHash, RoHash, RwHash string
	// RolePrefix is the role family ("" = Modulo): BuildSpec sets it from the row.
	RolePrefix string
}

// RedisACL renders the whole ACL file: the permanent users only, hashes only.
// Desktop users are runtime-only and never appear here, and ACL SAVE
// is never called.
func RedisACL(c Creds) string {
	const roCmds = "-@all +@read -@dangerous +scan +type +ttl +pttl +strlen +llen +hlen +scard +zcard +xlen +memory|usage +object|encoding +ping"
	return strings.Join([]string{
		"user default off",
		"user " + contracts.DatabaseRole(c.RolePrefix, "admin") + " on #" + c.AdminHash + " ~* &* +@all",
		"user app on #" + c.AppHash + " ~* &* +@all -@admin -debug",
		"user " + contracts.DatabaseRole(c.RolePrefix, "ro") + " on #" + c.RoHash + " ~* &* " + roCmds,
		"user " + contracts.DatabaseRole(c.RolePrefix, "rw") + " on #" + c.RwHash + " ~* &* " + roCmds + " +del +unlink +expire +pexpire +persist",
		"user " + contracts.DatabaseRole(c.RolePrefix, "health") + " on nopass resetkeys -@all +ping",
	}, "\n")
}

// BuildSpec is the container spec of a database row. It is pure: no Docker, no
// randomness. Names come from the row id (container_name, volume_name), never
// the slug. The caller checks the result with CheckSpec.
func BuildSpec(row db.Database, img Image, c Creds) dockerx.ContainerSpec {
	slug := row.Slug
	name := row.ContainerName.String
	c.RolePrefix = row.RolePrefix
	def := contracts.DatabaseDefaultsFor(contracts.DatabaseKind(row.Kind))
	mem := int(row.MemoryMb)
	s := dockerx.ContainerSpec{
		Name:            name,
		Image:           imageRefFor(row, img),
		User:            img.User,
		CapDrop:         []string{"ALL"},
		NoNewPrivileges: true,
		ReadOnly:        true,
		PidsLimit:       int64(def.Pids),
		Memory:          int64(mem) << 20,
		NanoCPUs:        int64(row.CpuMillis) * 1_000_000,
		Network:         dockerx.NetworkName(row.ProjectID.String()),
		Aliases:         []string{slug, name},
		Labels: map[string]string{
			contracts.LabelProject:  row.ProjectID.String(),
			contracts.LabelDatabase: row.ID.String(),
			contracts.LabelKind:     contracts.KindDatabase,
		},
		LogConfig:     deploy.LogConfig(),
		Mounts:        []dockerx.Mount{{Source: row.VolumeName.String, Target: img.Mount}},
		RestartPolicy: "unless-stopped",
	}
	stop := 30 * time.Second
	s.StopTimeout = &stop

	switch img.Kind {
	case contracts.DatabasePostgres:
		s.Env = []string{"POSTGRES_USER=" + contracts.DatabaseRole(c.RolePrefix, "admin"), "POSTGRES_DB=postgres", "POSTGRES_PASSWORD=" + c.PGThrowaway}
		s.Cmd = postgresCmd(mem)
		s.Tmpfs = map[string]string{
			"/tmp":                "size=64m,noexec,nosuid,nodev",
			"/var/run/postgresql": "size=16m,uid=70,gid=70,mode=0775",
		}
		s.ShmSize = 64 << 20
		s.Healthcheck = &dockerx.Healthcheck{
			Test:     []string{"CMD-SHELL", "pg_isready -q -h 127.0.0.1 -U " + contracts.DatabaseRole(c.RolePrefix, "admin") + " -d postgres"},
			Interval: 5 * time.Second, Timeout: 3 * time.Second, Retries: 5, StartPeriod: 20 * time.Second,
		}
	case contracts.DatabaseRedis:
		acl := RedisACL(c)
		s.Env = []string{"REDIS_ACL=" + acl}
		s.Cmd = []string{"sh", "-c", fmt.Sprintf(
			`printf "%%s\n" "$REDIS_ACL" > /tmp/users.acl && if grep -qxE "[0-9a-f]{64}" %s 2>/dev/null; then sed -i "s/^user app on #[0-9a-f]* /user app on #$(cat %s) /" /tmp/users.acl; fi && exec redis-server --aclfile /tmp/users.acl --bind 0.0.0.0 --protected-mode yes --port 6379 --dir /data --appendonly yes --appendfsync everysec --save "" --maxmemory %dmb --maxmemory-policy noeviction --slowlog-log-slower-than -1`,
			AppHashFile, AppHashFile, mem*75/100)}
		s.Tmpfs = map[string]string{"/tmp": "size=16m,noexec,nosuid,nodev"}
		s.Healthcheck = &dockerx.Healthcheck{
			Test:     []string{"CMD-SHELL", "redis-cli --no-auth-warning --user " + contracts.DatabaseRole(c.RolePrefix, "health") + " --pass nopass ping | grep -q PONG"},
			Interval: 5 * time.Second, Timeout: 3 * time.Second, Retries: 5, StartPeriod: 10 * time.Second,
		}
	}
	return s
}

// imageRefFor prefers the ref recorded on the row at creation, so a recreate
// uses the very image the data was written by.
func imageRefFor(row db.Database, img Image) string {
	if row.ImageRef.Valid && row.ImageRef.String != "" {
		return row.ImageRef.String
	}
	return img.Ref
}

// postgresCmd scales the memory settings with the limit. 512 MB gives the
// documented numbers; smaller limits get proportionally less.
func postgresCmd(memMB int) []string {
	shared := max(memMB/4, 16)
	cache := max(memMB/2, 32)
	workMem, maxConn := 4, 50
	if memMB < 512 {
		workMem, maxConn = 2, 30
	}
	return []string{
		"postgres",
		"-c", "listen_addresses=*",
		"-c", fmt.Sprintf("max_connections=%d", maxConn),
		"-c", fmt.Sprintf("shared_buffers=%dMB", shared),
		"-c", fmt.Sprintf("work_mem=%dMB", workMem),
		"-c", fmt.Sprintf("effective_cache_size=%dMB", cache),
		"-c", "password_encryption=scram-sha-256",
		"-c", "temp_file_limit=1GB",
		"-c", "ssl=off",
		"-c", "unix_socket_directories=/var/run/postgresql",
		"-c", "log_min_messages=warning",
		"-c", "log_statement=none",
		"-c", "log_min_error_statement=panic",
		"-c", "log_min_duration_statement=-1",
		// Terse errors: no DETAIL line, so a row value in a constraint or unique
		// violation ("Key (email)=(a@b.c) already exists") never reaches the logs.
		"-c", "log_error_verbosity=terse",
	}
}

// CheckSpec is DatabaseHardeningProblems against the static table, plus the
// facts only this package knows (a Postgres mount is one of the two valid paths).
func CheckSpec(s dockerx.ContainerSpec, img Image) []string {
	p := dockerx.DatabaseHardeningProblems(s, img.Mount)
	switch img.Kind {
	case contracts.DatabasePostgres:
		if img.Mount != "/var/lib/postgresql" && img.Mount != "/var/lib/postgresql/data" {
			p = append(p, fmt.Sprintf("postgres data mount %q is not an allowed path", img.Mount))
		}
	case contracts.DatabaseRedis:
		if img.Mount != "/data" {
			p = append(p, fmt.Sprintf("redis data mount %q is not /data", img.Mount))
		}
	}
	if len(s.Mounts) == 1 && s.Mounts[0].Target != img.Mount {
		p = append(p, "the data mount does not match the table")
	}
	if s.Image == "" || !strings.Contains(s.Image, "@sha256:") {
		p = append(p, "the image is not pinned by digest")
	}
	return p
}
