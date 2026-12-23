// Package cratemgr is the agent's crate manager: it turns the rows the
// panel inserts (buckets, bucket_links) into Garage buckets and keys, and injects a
// link's variables into a deploy. It follows dbmgr: a Service per job type, one row per
// crate, per-crate locks, sealed secrets, a reconcile that heals.
//
// Rules this package keeps:
//
//   - Every Garage key is generated here and SEALED INTO THE ROW before it exists in
//     Garage (provisionKey is the only caller of ImportKey; a test enforces that), so a
//     crash can never leave a key whose secret nobody holds. Key ids are always fresh:
//     Garage never lets a deleted id be imported again.
//   - The browse key gets the bucket's owner permission only while CORS is being set.
//     App link keys are read and write on their one bucket and never owner.
//   - Nothing here logs or returns a key, a secret, a presigned URL or Garage's response
//     text. Failures are fixed codes (contracts.CrateErr*) and step names.
//   - Quotas are approximate: Garage checks a write against the quota when it is
//     accepted, concurrent writers can overshoot, and unfinished multipart parts are not
//     counted by Garage at all (this package adds them to the usage it reports).
package cratemgr
