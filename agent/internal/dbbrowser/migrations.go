package dbbrowser

import (
	"context"
	"errors"
	"time"

	"github.com/ashis05/modulo/agent/internal/db"
	"github.com/ashis05/modulo/agent/internal/migreader"
	"github.com/ashis05/modulo/contracts"
	"github.com/google/uuid"
)

// modeMigrations is the jobMode of a migrations_read job. The request itself is a read
// (db_requests.mode = 'read') and the action is database.read, like db_read.
const modeMigrations = "migrations"

// migrationsDeadline is the helper's own deadline for each constant statement (the
// statement timeout of the migrations reader); the hard kill comes killGrace later.
const migrationsDeadline = 5 * time.Second

// Migrations handles a migrations_read job (action database.read). It goes through the
// same claim, authorization, sealing and result delivery as db_read; only the statements differ
// and they are constants chosen by package migreader.
func (h *Handler) Migrations(ctx context.Context, job db.Job) error {
	return h.handle(ctx, job, modeMigrations)
}

// runMigrations runs after run() has checked the role, the sign-in gate, the database and the
// sealed input. It checks that the app in the request is linked to this database, then runs
// the reader's constant statements one at a time through the one-shot helper.
func (h *Handler) runMigrations(ctx context.Context, req db.DbRequest, row db.Database, in contracts.DbRequestInput) outcome {
	appID, err := uuid.Parse(in.App)
	if err != nil || row.Kind != string(contracts.DatabasePostgres) {
		return failed(contracts.DbErrBadRequest)
	}
	linked, err := h.d.Q.MigrationsAppLinked(ctx, db.MigrationsAppLinkedParams{AppID: appID, DatabaseID: row.ID, ProjectID: req.ProjectID})
	if err != nil {
		if ctx.Err() != nil {
			return outcome{}
		}
		return failed(codeInternal)
	}
	if !linked {
		return refused(contracts.DbErrForbidden)
	}
	rel, ok := h.lim.acquire(ctx, row.ID)
	if !ok {
		if ctx.Err() != nil {
			return outcome{}
		}
		oc := refused(contracts.DbErrBusy)
		oc.body = &contracts.DbResultBody{Error: &contracts.DbError{Message: "too many queries are running; try again in a moment"}}
		return oc
	}
	defer rel()

	start := time.Now()
	var bad *outcome // the first statement that did not end "done" without a database error
	totalBytes := 0
	run := func(ctx context.Context, sql string) (*contracts.DbResultBody, error) {
		oc := h.runHelperFor(ctx, req, row, contracts.DbRequestInput{Op: contracts.DbOpPgQuery, SQL: sql, MaxRows: contracts.MigrationsMaxPerTool + 1}, migrationsDeadline)
		totalBytes += oc.bytes
		if oc.status == "" {
			return nil, ctx.Err() // shutting down
		}
		if oc.body != nil && (oc.status == "done" || oc.body.Error != nil && oc.status == "failed") {
			return oc.body, nil // a database error (no grant, odd table) is data for the reader
		}
		bad = &oc
		return nil, errors.New("helper did not answer")
	}
	res, err := migreader.Read(ctx, run)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return outcome{}
		case bad != nil:
			return *bad
		}
		return failed(codeInternal)
	}
	ms := int(time.Since(start).Milliseconds())
	return outcome{
		status: "done", rows: len(res.Migrations), bytes: totalBytes, ms: ms,
		body: &contracts.DbResultBody{MS: ms, Migrations: &res},
	}
}
