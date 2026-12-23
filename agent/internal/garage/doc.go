// Package garage is the agent's client for Garage (crate storage): the v2 admin
// API over HTTP (bearer token, no SDK) and a thin S3 helper for the few calls the
// admin API cannot make (CORS, multipart sweep, emptying a bucket).
//
// The admin token and the keys never reach a log or an error. Every
// failure is mapped to a fixed Kind; Garage's response body (which can echo ids)
// is read for the mapping and then dropped, never wrapped into an error.
package garage
