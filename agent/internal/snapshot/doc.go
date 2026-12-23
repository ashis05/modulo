// Package snapshot is the agent side of the pre-release database snapshots:
// a safety net taken just before a release command runs
// and before a restore, not a backup.
//
// A snapshot is a pg_dump custom-format archive of one linked Postgres database,
// made in the same hardened one-shot helper the backups use (backup.DumpProducer,
// dockerx.DumpHelperSpec: the database's own image, its project network, the
// password on stdin), encrypted with age as it is written, and stored as
// <uuid>.dump.age (mode 0600) in the agent-only snapshots directory (mode 0700).
// The age identity is derived from the agent's own key (secrets.Keypair), so only
// this agent can read a snapshot back; a snapshot cannot be opened by anything a
// user holds. No plaintext byte touches the disk. The file name is a generated
// uuid, never anything a user chose, and every path is checked to stay inside the
// directory.
//
// The release_snapshots row is the truth. It exists before the first byte is
// written, becomes ready only when bytes, plain_bytes, sha256, key_id, pg_major
// and the file all exist, and older snapshots are pruned (the last 3 per database
// and kind stay) before a new one flips to ready. The sweeper reconciles files and
// rows. Limits: SNAPSHOT_MAX_BYTES per snapshot (above it the snapshot is skipped,
// not failed) and SNAPSHOT_BUDGET_BYTES for everything ready.
//
// No log line, error or result carries a password, a key or dump content: only
// ids, sizes and fixed codes.
package snapshot
