// Package changeapply is the change_apply job: it applies one
// change request that a project admin approved, or that an admin's own push
// recorded as already decided. It is the only code that applies a request, for
// all four kinds.
//
// What every kind guarantees:
//   - The job's requester is the request's decided_by, and has deploy.approve in
//     the request's project right now. Anything else is refused.
//   - The whole decision is taken under the request row lock and a per-project
//     advisory lock, so a second job for the same request, or an apply and a
//     modulo.yml build in the same project, never interleave.
//   - A request leaves "applying" exactly once: to applied, failed, or (push
//     only) back to pending or superseded. The row writes and the builds or
//     deployments they queue commit together, so a crash before the commit
//     leaves the request applying with nothing queued (the retry redoes it) and
//     a crash after leaves it applied (a retry is a no-op).
//   - Failure text is fixed wording, never row data, tokens or secrets.
package changeapply
