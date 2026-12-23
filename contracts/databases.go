package contracts

// DatabasePayload is the payload for database_create, database_restart,
// database_delete and database_rotate_password. No password, no URL, no user
// text: the agent reads the row.
type DatabasePayload struct {
	DatabaseID string `json:"database_id"`
}

// Final backup choices on a database delete. "require" is the default: when
// the project has a usable backup target the agent takes a final backup first.
// "skip" is the typed "no backup" override; the agent re-checks backup.manage.
const (
	FinalBackupRequire = "require"
	FinalBackupSkip    = "skip"
)

// DatabaseDeletePayload is the payload for database_delete: DatabasePayload plus
// the user's final backup choice. Empty means "require".
type DatabaseDeletePayload struct {
	DatabaseID  string `json:"database_id"`
	FinalBackup string `json:"final_backup,omitempty"`
}

// DatabaseUsagePayload is the payload for database_usage.
type DatabaseUsagePayload struct{}

// DatabaseKind mirrors the CHECK on databases.kind.
type DatabaseKind string

const (
	DatabasePostgres DatabaseKind = "postgres"
	DatabaseRedis    DatabaseKind = "redis"
)

// DatabaseStatus mirrors the CHECK on databases.status.
type DatabaseStatus string

const (
	DatabaseCreating   DatabaseStatus = "creating"
	DatabaseReady      DatabaseStatus = "ready"
	DatabaseRestarting DatabaseStatus = "restarting"
	DatabaseError      DatabaseStatus = "error"
	DatabaseDeleting   DatabaseStatus = "deleting"
	// DatabaseRenaming: database_rename is copying the data and switching the
	// names. The database is down and nothing else touches it.
	DatabaseRenaming DatabaseStatus = "renaming"
)

// DefaultRolePrefix is the default role family (modulo_admin, modulo_ro,
// modulo_rw, modulo_health). databases.role_prefix
// holds the family a database really has; an empty value means this one.
const DefaultRolePrefix = "modulo"

// DatabaseRole is the name of one of the platform roles inside a database:
// purpose is "admin", "ro", "rw" or (Redis only) "health". The names are
// <prefix>_<purpose>. An empty prefix is DefaultRolePrefix.
func DatabaseRole(prefix, purpose string) string {
	if prefix == "" {
		prefix = DefaultRolePrefix
	}
	return prefix + "_" + purpose
}

// DatabaseHealth mirrors the CHECK on databases.health.
type DatabaseHealth string

const (
	DatabaseHealthy   DatabaseHealth = "healthy"
	DatabaseUnhealthy DatabaseHealth = "unhealthy"
	DatabaseStarting  DatabaseHealth = "starting"
	DatabaseStopped   DatabaseHealth = "stopped"
	DatabaseMissing   DatabaseHealth = "missing"
)

// DatabaseCreatedVia mirrors the CHECK on databases.created_via.
type DatabaseCreatedVia string

const (
	DatabaseViaPanel     DatabaseCreatedVia = "panel"
	DatabaseViaModuloYml DatabaseCreatedVia = "modulo_yml"
)

// Container labels. Databases never carry LabelApp or LabelDeployment.
const (
	LabelDatabase = "modulo.database" // value: database id
	LabelKind     = "modulo.kind"     // value: "database"
	LabelDbq      = "modulo.dbq"      // value: "1" on browser helper containers
)

// KindDatabase is the value of LabelKind on database containers.
const KindDatabase = "database"

// Limits. They are also written in migration 00005 (the limits trigger and the
// column CHECKs); a test fails on drift.
const (
	MaxDatabasesPerProject  = 4
	MaxDatabasesPlatform    = 12
	DatabaseDiskBudgetMB    = 10240
	DatabaseMemoryBudgetMB  = 4096
	MaxYmlDatabasesPerBuild = 2
	MaxYmlDatabasesPerDay   = 4
)

// Offered major versions, default first. Digests live in agent/internal/dbmgr/images.go.
var (
	PostgresVersions = []string{"18", "17"}
	RedisVersions    = []string{"7", "8"}
)

// DatabaseDefaults are the limits a new database gets.
type DatabaseDefaults struct {
	MemoryMB    int `json:"memory_mb"`
	CPUMillis   int `json:"cpu_millis"`
	Pids        int `json:"pids"`
	DiskQuotaMB int `json:"disk_quota_mb"`
}

// PostgresDefaults and RedisDefaults: Redis runs with maxmemory at 75% of the limit (96 MB).
var (
	PostgresDefaults = DatabaseDefaults{MemoryMB: 512, CPUMillis: 1000, Pids: 200, DiskQuotaMB: 2048}
	RedisDefaults    = DatabaseDefaults{MemoryMB: 128, CPUMillis: 500, Pids: 64, DiskQuotaMB: 512}
)

// DatabaseDefaultsFor returns the defaults for a kind.
func DatabaseDefaultsFor(k DatabaseKind) DatabaseDefaults {
	if k == DatabaseRedis {
		return RedisDefaults
	}
	return PostgresDefaults
}

// DatabaseVersions returns the offered majors for a kind, default first.
func DatabaseVersions(k DatabaseKind) []string {
	if k == DatabaseRedis {
		return RedisVersions
	}
	return PostgresVersions
}

// Reserved name rules shared by the panel, the agent and modulo.yml.
const (
	// DatabaseSlugReservedPrefix: a database slug may not start with it (also an
	// SQL CHECK).
	DatabaseSlugReservedPrefix = "modulo-"
	// GatewaySlugPrefix: app slugs may not start with it (also an SQL CHECK).
	GatewaySlugPrefix = "dbg-"
)
