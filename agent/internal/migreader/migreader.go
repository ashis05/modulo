// Package migreader reads which migrations a user's database says it has applied.
//
// The rule that shapes everything here: only constant SQL runs. Every statement is a Go
// string constant in the table below. No table name, column, schema or value from the user
// or from the database is ever put into SQL text. Discovery is one fixed query; after it,
// at most one fixed SELECT per recognized tool, picked by comparing what the database
// answered with the constants. A name that is not in the table is ignored, never read.
//
// The package does not talk to a database itself: the caller supplies a Run function (the
// handler passes one that goes through the database browser's one-shot helper, read-only,
// with a short statement timeout).
package migreader

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ashis05/modulo/contracts"
)

// Result column positions of every read statement: name, applied_at, batch (all text).
const (
	colName = iota
	colAppliedAt
	colBatch
)

// How a tool's time column comes back.
const (
	timeNone    = iota // the tool records no time
	timeText           // the statement already formatted it as RFC 3339 UTC
	timeEpochMS        // bigint milliseconds since the epoch, as text
)

// Tool is one known migration tool: where its bookkeeping lives and the one statement that reads it.
type Tool struct {
	ID     string
	Schema string
	Table  string
	SQL    string // constant; LIMIT 201 so a 201st row shows that more exist
	time   int
}

// DiscoverSQL finds the known tables that exist (and that the reading role can see). It is
// the only discovery query and it has no parameters.
const DiscoverSQL = `SELECT table_schema::text, table_name::text FROM information_schema.tables ` +
	`WHERE table_type = 'BASE TABLE' AND (` +
	`(table_schema = 'public' AND table_name IN ('_prisma_migrations', 'knex_migrations', 'goose_db_version', 'django_migrations', 'schema_migrations', 'SequelizeMeta', 'migrations', 'alembic_version')) ` +
	`OR (table_schema = 'drizzle' AND table_name = '__drizzle_migrations')) ` +
	`ORDER BY 1, 2 LIMIT 20`

// Tools is the fixed table, in the order results are reported.
var Tools = []Tool{
	{ID: "prisma", Schema: "public", Table: "_prisma_migrations", time: timeText,
		SQL: `SELECT left(migration_name::text, 1000), to_char(finished_at::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), NULL::text ` +
			`FROM public._prisma_migrations WHERE rolled_back_at IS NULL ORDER BY started_at DESC LIMIT 201`},
	{ID: "drizzle", Schema: "drizzle", Table: "__drizzle_migrations", time: timeEpochMS,
		SQL: `SELECT left(hash::text, 1000), created_at::text, NULL::text ` +
			`FROM drizzle.__drizzle_migrations ORDER BY created_at DESC LIMIT 201`},
	{ID: "knex", Schema: "public", Table: "knex_migrations", time: timeText,
		SQL: `SELECT left(name::text, 1000), to_char(migration_time::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), batch::text ` +
			`FROM public.knex_migrations ORDER BY id DESC LIMIT 201`},
	{ID: "goose", Schema: "public", Table: "goose_db_version", time: timeText,
		SQL: `SELECT left(version_id::text, 1000), to_char(tstamp::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), NULL::text ` +
			`FROM public.goose_db_version WHERE is_applied AND version_id <> 0 ORDER BY id DESC LIMIT 201`},
	{ID: "django", Schema: "public", Table: "django_migrations", time: timeText,
		SQL: `SELECT left(app::text || '.' || name::text, 1000), to_char(applied::timestamptz AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), NULL::text ` +
			`FROM public.django_migrations ORDER BY id DESC LIMIT 201`},
	{ID: "rails", Schema: "public", Table: "schema_migrations", time: timeNone,
		SQL: `SELECT left(version::text, 1000), NULL::text, NULL::text ` +
			`FROM public.schema_migrations ORDER BY version DESC LIMIT 201`},
	{ID: "sequelize", Schema: "public", Table: "SequelizeMeta", time: timeNone,
		SQL: `SELECT left(name::text, 1000), NULL::text, NULL::text ` +
			`FROM public."SequelizeMeta" ORDER BY name DESC LIMIT 201`},
	{ID: "typeorm", Schema: "public", Table: "migrations", time: timeEpochMS,
		SQL: `SELECT left(name::text, 1000), "timestamp"::text, NULL::text ` +
			`FROM public.migrations ORDER BY id DESC LIMIT 201`},
	{ID: "alembic", Schema: "public", Table: "alembic_version", time: timeNone,
		SQL: `SELECT left(version_num::text, 1000), NULL::text, NULL::text ` +
			`FROM public.alembic_version ORDER BY version_num DESC LIMIT 201`},
}

// RunFunc runs ONE read-only statement and returns its single result. The statement is always
// one of the constants of this package. A Go error means the run itself failed (unreachable,
// timeout, cancelled); a statement error is body.Error.
type RunFunc func(ctx context.Context, sql string) (*contracts.DbResultBody, error)

// ErrDiscovery is returned when the discovery query itself failed.
var ErrDiscovery = errors.New("migreader: discovery failed")

// Read finds the known tools' tables and reads each one. A tool that exists but cannot be
// read (no grant, a table of the same name with another shape) goes to Unreadable; the others
// are still returned.
func Read(ctx context.Context, run RunFunc) (contracts.MigrationsApplied, error) {
	out := contracts.MigrationsApplied{Tools: []string{}, Unreadable: []string{}, Migrations: []contracts.AppliedMigration{}}
	body, err := run(ctx, DiscoverSQL)
	if err != nil {
		return out, fmt.Errorf("discover migration tables: %w", err)
	}
	if body == nil || body.Error != nil {
		return out, ErrDiscovery
	}
	found := map[string]bool{}
	for _, row := range rowsOf(body) {
		if len(row) < 2 || row[0].V == nil || row[1].V == nil {
			continue
		}
		found[*row[0].V+"."+*row[1].V] = true // only ever compared with constants below
	}
	for _, t := range Tools {
		if !found[t.Schema+"."+t.Table] {
			continue
		}
		out.Tools = append(out.Tools, t.ID)
		b, err := run(ctx, t.SQL)
		if err != nil {
			return out, fmt.Errorf("read %s migrations: %w", t.ID, err)
		}
		if b == nil || b.Error != nil {
			out.Unreadable = append(out.Unreadable, t.ID)
			continue
		}
		rows := rowsOf(b)
		if len(rows) > contracts.MigrationsMaxPerTool {
			rows = rows[:contracts.MigrationsMaxPerTool]
			out.Truncated = true
		}
		for _, r := range rows {
			if len(r) <= colBatch {
				continue
			}
			out.Migrations = append(out.Migrations, contracts.AppliedMigration{
				Tool:      t.ID,
				Name:      CleanName(cellText(r[colName])),
				AppliedAt: parseTime(t.time, r[colAppliedAt]),
				Batch:     parseBatch(r[colBatch]),
			})
		}
	}
	out.Recognized = len(out.Tools) > 0
	return out, nil
}

// rowsOf returns the rows of a single-statement body (or the first statement of a run).
func rowsOf(b *contracts.DbResultBody) [][]contracts.DbCell {
	if b.Rows != nil || len(b.Statements) == 0 {
		return b.Rows
	}
	return b.Statements[0].Rows
}

func cellText(c contracts.DbCell) string {
	if c.V == nil {
		return ""
	}
	return *c.V
}

// CleanName makes a migration name safe to hand on: valid UTF-8, no control or formatting
// characters (a name may hold line breaks or escape sequences), at most MigrationNameMax
// characters. The name is user text; it is never logged.
func CleanName(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n >= contracts.MigrationNameMax {
			break
		}
		if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func parseTime(kind int, c contracts.DbCell) *string {
	if c.V == nil {
		return nil
	}
	var t time.Time
	switch kind {
	case timeText:
		p, err := time.Parse(time.RFC3339, *c.V)
		if err != nil {
			return nil
		}
		t = p
	case timeEpochMS:
		ms, err := strconv.ParseInt(strings.TrimSpace(*c.V), 10, 64)
		if err != nil {
			return nil
		}
		t = time.UnixMilli(ms).UTC()
	default:
		return nil
	}
	if y := t.Year(); y < 1990 || y > 2200 {
		return nil // not a plausible apply time; show none rather than nonsense
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

func parseBatch(c contracts.DbCell) *int {
	if c.V == nil {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(*c.V))
	if err != nil || n < 0 || n > 1<<30 {
		return nil
	}
	return &n
}
