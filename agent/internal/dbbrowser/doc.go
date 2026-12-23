// Package dbbrowser is the agent side of the panel's database browser:
// the db_read and db_write job handlers, the concurrency limit, sealing
// the result to the per-request key, and the sweep that purges leftovers. It
// drives the modulo-dbq helper through dockerx.RunOneShot. Never log SQL, values,
// rows or Postgres error text.
package dbbrowser
