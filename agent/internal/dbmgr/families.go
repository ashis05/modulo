package dbmgr

import (
	"context"
	"fmt"

	"github.com/ashis05/modulo/agent/internal/runtimenames"
	"github.com/jackc/pgx/v5/pgconn"
)

// execer is the part of a pgx transaction SetNewDatabaseFamilies uses.
type execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// SetNewDatabaseFamilies tells the databases triggers (migrations 00013 and
// 00014) which name and role family the NEXT insert into databases in this
// transaction gets: DATABASE_NAME_PREFIX and DATABASE_ROLE_PREFIX. The
// settings are transaction-local, so nothing leaks to another statement.
func SetNewDatabaseFamilies(ctx context.Context, tx execer) error {
	n := runtimenames.Get()
	if _, err := tx.Exec(ctx, `SELECT set_config('modulo.db_name_prefix', $1, true), set_config('modulo.db_role_prefix', $2, true)`,
		n.DatabaseNamePrefix, n.DatabaseRolePrefix); err != nil {
		return fmt.Errorf("set the new database name family: %w", err)
	}
	return nil
}
