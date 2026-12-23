// Package releasectl runs the two rollback actions: the
// release_rollback job ("Undo last migration": the app's own rollback command in
// a release twin of the live image) and the release_restore job (restore a
// database from a snapshot).
//
// Both jobs are admin-only (authz.JobAction maps them to deploy.approve) and carry
// a requester. A member's click never becomes one of these jobs directly: it files a
// change request, and an approved request is turned into a queued release_runs
// row and the job, with the approver as requester, by changeapply.
//
// What each handler guarantees:
//   - The release_runs row named in the payload is checked against the job
//     (same project, right kind, same requester) before anything is touched, then
//     claimed by a compare-and-set (queued to running), so a replayed job runs once.
//   - The requester's sign-in and deploy.approve role are checked again inside the
//     handler, on top of the queue's check.
//   - Only one action runs per app (the database's partial unique index) and none
//     while a deploy of the app, or of any app a restore touches, is queued or
//     running (the deploy lock of each app is held for the whole action).
//   - Output goes through a logsink.Sink into release_log_lines, redacting every env
//     value and database password registered before the first line is written.
//   - A row leaves running exactly once, with a fixed error code, never output.
//   - Nothing here publishes a port, mounts a volume or joins modulo_internal; the
//     rollback container is the app's hardened twin and the restore helper is the
//     dump helper (database image, project network only, stdin only).
package releasectl
