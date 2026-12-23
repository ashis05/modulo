// Package backup is the agent's side of backups: the S3 client for a project's
// own bucket, age encryption to the project's public key, the saved target, and
// the jobs built on them (backup_test, the pipeline, schedule, retention and
// restore).
//
// Rules this package keeps:
//   - S3 credentials come sealed (the browser sealed them to the agent's key).
//     They are opened for one job, used, and dropped. Nothing here returns,
//     logs or stores them.
//   - Errors are fixed codes (Error). The raw error from the S3 client, which can
//     hold a host name, a bucket name or a request id, is never stored or logged.
//   - Backups are encrypted to the project's age PUBLIC key. The private key
//     never reaches the agent except, sealed, for one restore.
//   - Nothing is written to disk.
package backup
