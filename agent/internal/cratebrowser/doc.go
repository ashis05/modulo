// Package cratebrowser runs the crate file browser's jobs (crate_read and crate_write).
// It mirrors dbbrowser: the panel seals each request to the agent, the agent opens it,
// re-checks the requester's role, calls Garage's S3 API with the crate's browse key and
// seals the answer to a one-shot key only the panel holds, then NOTIFYs crate_results.
//
// No object bytes pass through here: an upload or a download is a presigned URL (300 s,
// one object, one verb, signed for https://s3.<base domain>) sealed into the result.
// Nothing in this package logs an object key, a presigned URL, an upload id, a key id or
// a secret; every failure is one of the fixed codes in contracts.
package cratebrowser
