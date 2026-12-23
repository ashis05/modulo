package contracts

// The release command, rollbacks and pre-release snapshots.
// The strings below mirror CHECK constraints in
// db/migrations/00020_release_command.sql.

const (
	// JobReleaseRollback runs an app's rollback command ("Undo last migration").
	// It runs as the admin who clicked, or who approved a member's request.
	JobReleaseRollback JobType = "release_rollback"
	// JobReleaseRestore restores a database from a snapshot. Same requester rule.
	JobReleaseRestore JobType = "release_restore"
)

// ReleaseRollbackPayload is the payload for JobReleaseRollback. The release_runs
// row (kind rollback_command, queued) holds everything else; the agent reads it
// and checks the app, the project and the requester's role again.
type ReleaseRollbackPayload struct {
	RunID string `json:"run_id"`
}

// ReleaseRestorePayload is the payload for JobReleaseRestore. The release_runs
// row (kind restore, queued) names the snapshot.
type ReleaseRestorePayload struct {
	RunID string `json:"run_id"`
}

// ReleaseRunKind mirrors the CHECK on release_runs.kind.
type ReleaseRunKind string

const (
	// ReleaseKindRelease is the release command of a deploy.
	ReleaseKindRelease ReleaseRunKind = "release"
	// ReleaseKindRollback is the rollback command ("Undo last migration").
	ReleaseKindRollback ReleaseRunKind = "rollback_command"
	// ReleaseKindRestore is a restore of a snapshot.
	ReleaseKindRestore ReleaseRunKind = "restore"
)

// ReleaseRunStatus mirrors the CHECK on release_runs.status. Queued and running
// have no finished_at; every other status has one.
type ReleaseRunStatus string

const (
	ReleaseQueued    ReleaseRunStatus = "queued"
	ReleaseRunning   ReleaseRunStatus = "running"
	ReleaseSucceeded ReleaseRunStatus = "succeeded"
	ReleaseFailed    ReleaseRunStatus = "failed"
	ReleaseTimedOut  ReleaseRunStatus = "timed_out"
	ReleaseCancelled ReleaseRunStatus = "cancelled"
	ReleaseSkipped   ReleaseRunStatus = "skipped"
)

// SnapshotKind mirrors the CHECK on release_snapshots.kind.
type SnapshotKind string

const (
	// SnapshotPreRelease is taken just before a release command runs.
	SnapshotPreRelease SnapshotKind = "pre_release"
	// SnapshotPreRestore is the safety copy taken just before a restore.
	SnapshotPreRestore SnapshotKind = "pre_restore"
)

// SnapshotStatus mirrors the CHECK on release_snapshots.status.
type SnapshotStatus string

const (
	SnapshotWriting       SnapshotStatus = "writing"
	SnapshotReady         SnapshotStatus = "ready"
	SnapshotFailed        SnapshotStatus = "failed"
	SnapshotSkippedTooBig SnapshotStatus = "skipped_too_large"
	SnapshotPruned        SnapshotStatus = "pruned"
)

// Release error codes: fixed strings stored in release_runs.error_code and shown
// by the panel. Never command output, never a name from the user's database.
const (
	ReleaseErrCommandFailed   = "command_failed"   // the command exited non-zero
	ReleaseErrTimedOut        = "timed_out"        // the release timeout ran out
	ReleaseErrNotStarted      = "not_started"      // the container could not start (for example no /bin/sh in the image)
	ReleaseErrCancelled       = "cancelled"        // the job was cancelled or the agent stopped
	ReleaseErrInterrupted     = "interrupted"      // the agent stopped mid-run; set by the startup recovery pass
	ReleaseErrSnapshotFailed  = "snapshot_failed"  // the pre-release snapshot could not be taken, so the release did not run
	ReleaseErrNoCommand       = "no_command"       // the app has no release or rollback command
	ReleaseErrNoSnapshot      = "no_snapshot"      // the snapshot is gone, pruned or not ready
	ReleaseErrSnapshotCorrupt = "snapshot_corrupt" // the file does not match its stored sha256
	ReleaseErrKeyMismatch     = "key_mismatch"     // the agent can no longer decrypt the snapshot
	ReleaseErrPgMajor         = "pg_major"         // the database is a different Postgres major than the snapshot
	ReleaseErrSafetyCopy      = "safety_copy"      // the safety copy before a restore failed, so nothing was restored
	ReleaseErrRestoreFailed   = "restore_failed"   // pg_restore failed; the previous data is still in place
	ReleaseErrForeignObjects  = "foreign_objects"  // the database holds objects the app role does not own, so a restore as the app cannot replace it; nothing was changed
	ReleaseErrBusy            = "busy"             // a deploy or another rollback of the app is running
	ReleaseErrNotAllowed      = "not_allowed"      // the requester no longer has deploy.approve
	ReleaseErrNotFound        = "not_found"        // the run, app, database or link is not as the request said
	ReleaseErrNotLive         = "not_live"         // the app has no live deployment whose image could run the rollback command
	ReleaseErrDbInUse         = "db_in_use"        // connections to the database did not end after the apps were stopped, so nothing was restored
	ReleaseErrAppStart        = "app_start_failed" // the restore finished, but an app that was stopped for it did not start again
	ReleaseErrCommandChanged  = "command_changed"  // the app's rollback command is not the one this run was created with
	ReleaseErrInternal        = "internal"
)

// Caps. The parser (agent/internal/moduloyml) and the CHECKs on apps have the
// same numbers; a test keeps the parser's equal to these.
const (
	// ReleaseCommandMaxLen is the longest release or rollback command, in characters.
	ReleaseCommandMaxLen = 1024
	// ReleaseTimeoutMin, ReleaseTimeoutMax and ReleaseTimeoutDefault are in seconds.
	ReleaseTimeoutMin     = 30
	ReleaseTimeoutMax     = 1800
	ReleaseTimeoutDefault = 600
	// SnapshotsKept is how many ready snapshots of one kind a database keeps.
	SnapshotsKept = 3
	// SnapshotMaxBytes is the default cap on one snapshot's dump (2 GiB), before
	// encryption. A bigger database is skipped with a warning, not a failure.
	SnapshotMaxBytes int64 = 2 << 30
	// SnapshotBudgetBytes is the default total of all ready snapshots (8 GiB).
	SnapshotBudgetBytes int64 = 8 << 30
	// ReleaseRunsKept is how many runs per app retention keeps at least.
	ReleaseRunsKept = 50
)
