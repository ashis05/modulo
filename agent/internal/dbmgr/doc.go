// Package dbmgr manages the Postgres and Redis containers of a project: create,
// restart, delete, the init scripts and roles, env injection, usage, reconcile
// and modulo.yml.
//
// Rules for every file here: the agent never joins
// a project network; admin work is docker exec with the script on stdin;
// nothing here may call Docker's Remove with volumes (a static test in dockerx
// enforces it, and only delete.go may call Remove at all); never log a password,
// URL or sealed value.
package dbmgr
