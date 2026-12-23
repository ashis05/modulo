package contracts

// Desktop access: everything in this file exists only for it and can be removed
// with it.

// DbLoginPayload is the payload for db_access_login and db_access_remove.
type DbLoginPayload struct {
	LoginID string `json:"login_id"`
}

// DbWindowPayload is the payload for db_access_open and db_access_close.
type DbWindowPayload struct {
	WindowID string `json:"window_id"`
}

// DbAccessReapPayload is the payload for db_access_reap.
type DbAccessReapPayload struct{}

// DbLoginStatus mirrors the CHECK on db_logins.status.
type DbLoginStatus string

const (
	DbLoginPending DbLoginStatus = "pending"
	DbLoginReady   DbLoginStatus = "ready"
	DbLoginFailed  DbLoginStatus = "failed"
	DbLoginRevoked DbLoginStatus = "revoked"
)

// DbAccessLevel mirrors the CHECK on db_logins.access.
type DbAccessLevel string

const (
	DbAccessRead  DbAccessLevel = "read"
	DbAccessWrite DbAccessLevel = "write"
)

// DbLoginRevokedReason mirrors the CHECK on db_logins.revoked_reason.
type DbLoginRevokedReason string

const (
	DbRevokedUser        DbLoginRevokedReason = "user"
	DbRevokedAdmin       DbLoginRevokedReason = "admin"
	DbRevokedRoleLost    DbLoginRevokedReason = "role_lost"
	DbRevokedBlocked     DbLoginRevokedReason = "blocked"
	DbRevokedDbDeleted   DbLoginRevokedReason = "db_deleted"
	DbRevokedOrphanSweep DbLoginRevokedReason = "orphan_sweep"
)

// DbWindowStatus mirrors the CHECK on db_access_windows.status.
type DbWindowStatus string

const (
	DbWindowRequested DbWindowStatus = "requested"
	DbWindowOpen      DbWindowStatus = "open"
	DbWindowFailed    DbWindowStatus = "failed"
	DbWindowClosed    DbWindowStatus = "closed"
)

// DbWindowClosedReason mirrors the CHECK on db_access_windows.closed_reason.
type DbWindowClosedReason string

const (
	DbClosedUser      DbWindowClosedReason = "user"
	DbClosedAdmin     DbWindowClosedReason = "admin"
	DbClosedExpired   DbWindowClosedReason = "expired"
	DbClosedRoleLost  DbWindowClosedReason = "role_lost"
	DbClosedBlocked   DbWindowClosedReason = "blocked"
	DbClosedDbDeleted DbWindowClosedReason = "db_deleted"
	DbClosedReplaced  DbWindowClosedReason = "replaced"
)

// Access window lengths and local ports.
const (
	DbAccessDefaultMinutes    = 60
	DbAccessMinMinutes        = 15
	DbAccessMaxMinutes        = 1440
	DbAccessMaxConnections    = 5
	DbAccessLocalPortPostgres = 15432
	DbAccessLocalPortRedis    = 16379
)
