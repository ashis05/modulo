package contracts

// Backups, restores and SQL dump downloads. Every payload holds ids
// only: the agent reads the rows. Nothing here carries a key, a credential or a
// byte of data.

const (
	// JobBackupTest checks a project's backup target: it writes, lists, reads and
	// deletes a small encrypted object.
	JobBackupTest JobType = "backup_test"
	// JobBackupRun backs up one database to its project's bucket.
	JobBackupRun JobType = "backup_run"
	// JobBackupPrune applies retention to one database's backups.
	JobBackupPrune JobType = "backup_prune"
	// JobBackupSchedule is a system job that requeues itself and starts due backups.
	JobBackupSchedule JobType = "backup_schedule"
	// JobBackupRestore restores one backup with a private key the user pasted.
	JobBackupRestore JobType = "backup_restore"
	// JobBackupPrefixMove copies every object of one backup target (or of the system
	// backup) from its current prefix to a new one in the same bucket, checks each
	// copy, then switches the saved prefix and the stored object keys in one
	// transaction. Platform admins only. The old objects are never deleted.
	JobBackupPrefixMove JobType = "backup_prefix_move"
	// JobDbDump makes a SQL dump for a one-time download.
	JobDbDump JobType = "db_dump"
	// JobSystemBackupRun backs up Modulo's own state to the platform admin's bucket.
	JobSystemBackupRun JobType = "system_backup_run"
	// JobSystemBackupTest checks the system backup target.
	JobSystemBackupTest JobType = "system_backup_test"
)

// BackupTestPayload is the payload for backup_test. The job's project_id is the
// project; the payload repeats it so a mismatch is caught, not trusted.
type BackupTestPayload struct {
	ProjectID string `json:"project_id"`
}

// BackupRunPayload is the payload for backup_run: the backups row to run.
type BackupRunPayload struct {
	BackupID string `json:"backup_id"`
}

// BackupPrunePayload is the payload for backup_prune (one database).
type BackupPrunePayload struct {
	DatabaseID string `json:"database_id"`
}

// BackupSchedulePayload is the payload for backup_schedule.
type BackupSchedulePayload struct{}

// BackupRestorePayload is the payload for backup_restore. The private key is in
// restore_requests.sealed_input, never here.
type BackupRestorePayload struct {
	RestoreID string `json:"restore_id"`
}

// DbDumpPayload is the payload for db_dump. The per-request key is in
// db_dumps.sealed_input, never here.
type DbDumpPayload struct {
	DumpID string `json:"dump_id"`
}

// DbDumpInput is the JSON the panel seals to the agent in db_dumps.sealed_input:
// the per-request PUBLIC key (standard base64, 32 bytes) every chunk is sealed to.
// The private half stays in the panel's memory.
type DbDumpInput struct {
	ResultKey string `json:"result_key"`
}

// SystemBackupPayload is the payload for system_backup_run and system_backup_test.
type SystemBackupPayload struct{}

// BackupCredentials is the JSON the browser seals to the agent's key and the
// panel stores in project_backup_targets.sealed_credentials. The panel never
// sees it in the clear and no route returns it.
type BackupCredentials struct {
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
}

// BackupKind mirrors the CHECK on backups.kind.
type BackupKind string

const (
	BackupDaily  BackupKind = "daily"
	BackupWeekly BackupKind = "weekly"
	BackupFinal  BackupKind = "final"
	BackupManual BackupKind = "manual"
)

// BackupStatus mirrors the CHECK on backups.status.
type BackupStatus string

const (
	BackupQueued  BackupStatus = "queued"
	BackupRunning BackupStatus = "running"
	BackupDone    BackupStatus = "done"
	BackupFailed  BackupStatus = "failed"
	BackupPruned  BackupStatus = "pruned"
)

// Fixed error codes for project_backup_targets.test_error_code, backups.error_code,
// restore_requests.error_code, db_dumps.error_code and databases.delete_blocked_code.
// Never a message: the panel maps each to a sentence. Every code matches ^[a-z_]{3,32}$.
const (
	BackupErrNotConfigured         = "not_configured"
	BackupErrTargetUntested        = "target_untested"
	BackupErrAuthFailed            = "auth_failed"
	BackupErrBucketMissing         = "bucket_missing"
	BackupErrEndpointUnreachable   = "endpoint_unreachable"
	BackupErrUploadFailed          = "upload_failed"
	BackupErrDumpFailed            = "dump_failed"
	BackupErrDbUnavailable         = "db_unavailable"
	BackupErrTimeout               = "timeout"
	BackupErrTooLarge              = "too_large"
	BackupErrKeyInvalid            = "key_invalid"
	BackupErrKeyMismatch           = "key_mismatch"
	BackupErrCorrupt               = "corrupt"
	BackupErrBusy                  = "busy"
	BackupErrInterrupted           = "interrupted"
	BackupErrInternal              = "internal"
	BackupErrRecipientInvalid      = "recipient_invalid"      // the saved age public key does not parse
	BackupErrCredentialsUnreadable = "credentials_unreadable" // the sealed credentials cannot be opened (the agent's key changed)
	BackupErrRlsForced             = "rls_forced"             // pg_dump refused a table with FORCE ROW LEVEL SECURITY
	BackupErrDbLocked              = "db_locked"              // a snapshot dump could not get its table locks within 30 s (a tenant holds a conflicting lock)
	BackupErrPruneFailed           = "prune_failed"           // a retention delete failed; retried next time
	BackupErrEmpty                 = "empty"                  // a Redis database with no keys: nothing to back up
)

// Limits for dump downloads. A dump goes through Modulo's database in
// sealed chunks, so it has a size limit; project backups have a much larger one.
const (
	// DumpChunkBytes is the size of one sealed chunk.
	DumpChunkBytes = 1 << 20
	// DumpMaxBytes is the most gzip a download dump may be (256 MiB).
	DumpMaxBytes = 256 << 20
	// DumpTTLMinutes is how long a finished dump waits for its one download.
	DumpTTLMinutes = 10
	// BackupMaxBytesDefault is the default ceiling for one project backup's ciphertext (20 GiB).
	BackupMaxBytesDefault int64 = 20 << 30
)

// LabelDump marks the one-shot dump helper (a container from the database's own
// image): value "1".
const LabelDump = "modulo.dump"

// BackupRestoreInput is the JSON the browser seals to the agent's key and the
// panel stores in restore_requests.sealed_input. The agent nulls the column
// when it claims the request and keeps the key in memory for that one job. No
// route, log line, audit row or job payload ever carries it.
type BackupRestoreInput struct {
	PrivateKey string `json:"private_key"`
}

// RestoreTarget mirrors the CHECK on restore_requests.target.
type RestoreTarget string

const (
	// RestoreScratch restores into a new managed database. Cannot harm anything.
	RestoreScratch RestoreTarget = "scratch"
	// RestoreSame restores over the live database. Not offered yet.
	RestoreSame RestoreTarget = "same"
)

// Fixed error codes for restores (restore_requests.error_code).
const (
	BackupErrKeyExpired    = "key_expired"    // the sealed key was swept before the agent opened it
	BackupErrObjectMissing = "object_missing" // the object is not in the bucket any more
	BackupErrUnsupported   = "unsupported"    // not restorable in this version (Redis, or a restore over the live database)
	BackupErrLimitReached  = "limit_reached"  // no room for another database in this project or on the server
	BackupErrScratchFailed = "scratch_failed" // the new scratch database did not come up
	BackupErrRestoreFailed = "restore_failed" // psql refused the dump: nothing was applied (one transaction)
)

// RestoreMaxAttempts is how many times one restore job tries (the first run and
// two retries). A failure after the scratch database exists removes that empty
// database and, for a failure that can change on retry, starts again with a fresh
// one while the key is still in the agent's memory.
const RestoreMaxAttempts = 3

// BackupMoveScope says which backup target a backup_prefix_move works on.
type BackupMoveScope string

const (
	BackupMoveProject BackupMoveScope = "project"
	BackupMoveSystem  BackupMoveScope = "system"
)

// BackupPrefixMovePayload is the payload of JobBackupPrefixMove. ProjectID is
// set for the project scope and empty for the system scope. ToPrefix follows the
// same rule as the saved prefix: ends in "/", no leading "/", no "..".
type BackupPrefixMovePayload struct {
	Scope     BackupMoveScope `json:"scope"`
	ProjectID string          `json:"project_id,omitempty"`
	ToPrefix  string          `json:"to_prefix"`
}
