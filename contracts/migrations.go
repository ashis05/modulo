package contracts

// Limits of the applied-migration reader. The agent enforces them; names come
// from the user's database, so they are data: capped and never logged.
const (
	MigrationsMaxPerTool = 200 // rows read per recognized table
	MigrationNameMax     = 200 // characters of a migration name kept
)

// AppliedMigration is one row of a migration tool's bookkeeping table.
type AppliedMigration struct {
	Tool      string  `json:"tool"`                              // prisma, drizzle, knex, goose, django, rails, sequelize, typeorm, alembic
	Name      string  `json:"name"`                              // at most MigrationNameMax characters, control characters removed
	AppliedAt *string `json:"applied_at" tstype:"string | null"` // RFC 3339 UTC, or null when the tool does not record a time
	Batch     *int    `json:"batch" tstype:"number | null"`      // Knex only
}

// MigrationsApplied is what the reader found in one database.
type MigrationsApplied struct {
	// Recognized is true when at least one known tool's table exists.
	Recognized bool `json:"recognized"`
	// Tools are the tools whose table exists, in a fixed order.
	Tools []string `json:"tools"`
	// Unreadable names tools whose table exists but could not be read (a missing grant, an odd shape).
	Unreadable []string `json:"unreadable"`
	// Migrations are newest first within each tool, at most MigrationsMaxPerTool per tool.
	Migrations []AppliedMigration `json:"migrations"`
	// Truncated is true when a tool had more than MigrationsMaxPerTool rows.
	Truncated bool `json:"truncated"`
}
